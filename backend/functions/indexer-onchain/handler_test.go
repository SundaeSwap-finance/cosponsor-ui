package main

import (
	"context"
	"crypto/ed25519"
	"math/big"
	"strings"
	"testing"

	"github.com/SundaeSwap-finance/cosponsor-ui/backend/dao/onchaindao"
	"github.com/SundaeSwap-finance/cosponsor-ui/backend/dao/proposaldao"
	"github.com/SundaeSwap-finance/cosponsor-ui/backend/shared/cip184"
	"github.com/SundaeSwap-finance/cosponsor-ui/backend/shared/proposalmetadata"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/rs/zerolog"
)

const (
	testAPIBaseURL = "https://api.cosponsor.preview.sundae.fi"
	testProposalID = "550e8400-e29b-41d4-a716-446655440000"
)

type fakeOnchainStore struct {
	upserted []onchaindao.AnchoredDocument
	deleted  []string
}

func (s *fakeOnchainStore) Upsert(_ context.Context, doc *onchaindao.AnchoredDocument) error {
	s.upserted = append(s.upserted, *doc)
	return nil
}

func (s *fakeOnchainStore) Delete(_ context.Context, anchorRef string) error {
	s.deleted = append(s.deleted, anchorRef)
	return nil
}

type fakeProposalStore struct {
	proposal      proposaldao.Proposal
	published     int
	reverted      int
	publishedSlot uint64
}

func (s *fakeProposalStore) GetConsistent(_ context.Context, id string) (proposaldao.Proposal, error) {
	if id != s.proposal.ProposalID {
		return proposaldao.Proposal{}, proposaldao.ErrNotFound
	}
	return s.proposal, nil
}

func (s *fakeProposalStore) MarkPublished(_ context.Context, id, txHash string, slot uint64) error {
	isNewPublication := s.proposal.IsDraft && s.proposal.PublicationTxHash == ""
	isReplay := !s.proposal.IsDraft && s.proposal.PublicationTxHash == txHash && s.proposal.PublicationSlot == slot
	if id != s.proposal.ProposalID || (!isNewPublication && !isReplay) {
		return proposaldao.ErrPublicationConflict
	}
	s.proposal.IsDraft = false
	s.proposal.PublicationTxHash = txHash
	s.proposal.PublicationSlot = slot
	s.published++
	s.publishedSlot = slot
	return nil
}

func (s *fakeProposalStore) RevertPublication(_ context.Context, id, txHash string, slot uint64) error {
	if id == s.proposal.ProposalID && txHash == s.proposal.PublicationTxHash && slot == s.proposal.PublicationSlot {
		s.proposal.IsDraft = true
		s.proposal.PublicationTxHash = ""
		s.proposal.PublicationSlot = 0
		s.reverted++
	}
	return nil
}

type testTransaction struct {
	ledger.Transaction
	metadata        common.TransactionMetadatum
	hash            common.Blake2b256
	valid           bool
	requiredSigners []common.Blake2b224
	witnessSet      common.TransactionWitnessSet
}

func (t testTransaction) Metadata() common.TransactionMetadatum   { return t.metadata }
func (t testTransaction) Hash() common.Blake2b256                 { return t.hash }
func (t testTransaction) IsValid() bool                           { return t.valid }
func (t testTransaction) RequiredSigners() []common.Blake2b224    { return t.requiredSigners }
func (t testTransaction) Witnesses() common.TransactionWitnessSet { return t.witnessSet }

type testWitnessSet struct {
	common.TransactionWitnessSet
	vkeys []common.VkeyWitness
}

func (w testWitnessSet) Vkey() []common.VkeyWitness { return w.vkeys }

type testIdentity struct {
	address string
	public  ed25519.PublicKey
	private ed25519.PrivateKey
	keyHash common.Blake2b224
}

func newTestIdentity(t *testing.T, seedByte byte) testIdentity {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	seed[0] = seedByte
	private := ed25519.NewKeyFromSeed(seed)
	public := private.Public().(ed25519.PublicKey)
	keyHash := common.Blake2b224Hash(public)
	address, err := common.NewAddressFromParts(
		common.AddressTypeKeyNone,
		common.AddressNetworkTestnet,
		keyHash[:],
		nil,
	)
	if err != nil {
		t.Fatalf("NewAddressFromParts() error = %v", err)
	}
	return testIdentity{
		address: address.String(),
		public:  public,
		private: private,
		keyHash: keyHash,
	}
}

func newPublicationTransaction(uri, hash string, signer testIdentity) testTransaction {
	txHash := common.Blake2b256Hash([]byte(uri + hash))
	signature := ed25519.Sign(signer.private, txHash[:])
	return testTransaction{
		metadata: governanceReferenceMetadata(uri, hash),
		hash:     txHash,
		valid:    true,
		requiredSigners: []common.Blake2b224{
			signer.keyHash,
		},
		witnessSet: testWitnessSet{vkeys: []common.VkeyWitness{{
			Vkey:      signer.public,
			Signature: signature,
		}}},
	}
}

func governanceReferenceMetadata(uri, hash string) common.TransactionMetadatum {
	return common.MetaMap{Pairs: []common.MetaPair{{
		Key: common.MetaInt{Value: big.NewInt(int64(cip184.MetadataLabel1694))},
		Value: common.MetaMap{Pairs: []common.MetaPair{
			{Key: common.MetaText{Value: "uri"}, Value: chunkMetadataText(uri)},
			{Key: common.MetaText{Value: "hash"}, Value: common.MetaText{Value: hash}},
		}},
	}}}
}

func chunkMetadataText(value string) common.TransactionMetadatum {
	if len(value) <= maxMetadataTextBytes {
		return common.MetaText{Value: value}
	}
	items := make([]common.TransactionMetadatum, 0, (len(value)+maxMetadataTextBytes-1)/maxMetadataTextBytes)
	for len(value) > 0 {
		chunkLength := min(len(value), maxMetadataTextBytes)
		items = append(items, common.MetaText{Value: value[:chunkLength]})
		value = value[chunkLength:]
	}
	return common.MetaList{Items: items}
}

func testDraft(t *testing.T, authorAddress string) (proposaldao.Proposal, string, string) {
	t.Helper()
	proposal := proposaldao.Proposal{
		ProposalID: testProposalID,
		UserID:     authorAddress,
		IsDraft:    true,
		Name:       "Publish me",
		Abstract:   "A summary",
		Motivation: "A reason",
		Rationale:  "An approach",
	}
	_, hash, err := proposalmetadata.Render(proposalmetadata.Content{
		Title:      proposal.Name,
		Abstract:   proposal.Abstract,
		Motivation: proposal.Motivation,
		Rationale:  proposal.Rationale,
	})
	if err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	return proposal, proposalmetadata.URL(testAPIBaseURL, proposal.ProposalID), hash
}

func TestExtractCIP184DocumentsJoinsLedgerSizedURIChunks(t *testing.T) {
	uri := proposalmetadata.URL(testAPIBaseURL, testProposalID)
	tx := testTransaction{
		metadata: governanceReferenceMetadata(uri, strings.Repeat("a", 64)),
		hash:     common.Blake2b256Hash([]byte("chunked-reference")),
	}

	docs := extractCIP184Documents(tx)
	if len(docs) != 1 {
		t.Fatalf("extractCIP184Documents() returned %d documents, want 1", len(docs))
	}
	if docs[0].ReferenceURI != uri {
		t.Fatalf("reference URI = %q, want %q", docs[0].ReferenceURI, uri)
	}

	labelValue, ok := metadatumForLabel(tx.metadata, cip184.MetadataLabel1694)
	if !ok {
		t.Fatal("test metadata is missing label 1694")
	}
	metadataMap := labelValue.(common.MetaMap)
	uriChunks := metadataMap.Pairs[0].Value.(common.MetaList)
	for i, item := range uriChunks.Items {
		if got := len([]byte(item.(common.MetaText).Value)); got > maxMetadataTextBytes {
			t.Fatalf("URI chunk %d is %d bytes, want at most %d", i, got, maxMetadataTextBytes)
		}
	}
}

func TestExtractCIP184DocumentsRejectsOversizedTextURI(t *testing.T) {
	uri := proposalmetadata.URL(testAPIBaseURL, testProposalID)
	metadata := common.MetaMap{Pairs: []common.MetaPair{{
		Key: common.MetaInt{Value: big.NewInt(int64(cip184.MetadataLabel1694))},
		Value: common.MetaMap{Pairs: []common.MetaPair{
			{Key: common.MetaText{Value: "uri"}, Value: common.MetaText{Value: uri}},
			{Key: common.MetaText{Value: "hash"}, Value: common.MetaText{Value: strings.Repeat("a", 64)}},
		}},
	}}}

	if docs := extractCIP184Documents(testTransaction{metadata: metadata}); len(docs) != 0 {
		t.Fatalf("extractCIP184Documents() returned %d documents for an invalid oversized text value", len(docs))
	}
}

func TestRollForwardPublishesLinkedDraftAndRollbackRevertsIt(t *testing.T) {
	author := newTestIdentity(t, 1)
	proposal, uri, hash := testDraft(t, author.address)
	uri = strings.Replace(uri, testAPIBaseURL, "https://metadata.example", 1)
	tx := newPublicationTransaction(uri, hash, author)
	proposals := &fakeProposalStore{proposal: proposal}
	onchain := &fakeOnchainStore{}
	handler := Handler{
		logger:    zerolog.Nop(),
		onchain:   onchain,
		proposals: proposals,
	}

	if err := handler.rollForward(context.Background(), tx, 12345, 0); err != nil {
		t.Fatalf("rollForward() error = %v", err)
	}
	if proposals.proposal.IsDraft {
		t.Fatal("rollForward() left proposal as a draft")
	}
	if proposals.proposal.PublicationTxHash != tx.Hash().String() || proposals.publishedSlot != 12345 {
		t.Fatalf("publication = (%q, %d), want (%q, 12345)", proposals.proposal.PublicationTxHash, proposals.publishedSlot, tx.Hash().String())
	}
	if len(onchain.upserted) != 1 {
		t.Fatalf("upsert count = %d, want 1", len(onchain.upserted))
	}
	if got := onchain.upserted[0]; got.ProposalID != testProposalID || got.SubjectKey != testProposalID {
		t.Fatalf("indexed proposal link = (%q, %q), want %q", got.ProposalID, got.SubjectKey, testProposalID)
	}

	if err := handler.rollBack(context.Background(), tx, 12345); err != nil {
		t.Fatalf("rollBack() error = %v", err)
	}
	if !proposals.proposal.IsDraft || proposals.proposal.PublicationTxHash != "" {
		t.Fatalf("rollback proposal state = draft:%v tx:%q", proposals.proposal.IsDraft, proposals.proposal.PublicationTxHash)
	}
	if proposals.reverted != 1 || len(onchain.deleted) != 1 {
		t.Fatalf("rollback calls = reverted:%d deleted:%d, want 1 each", proposals.reverted, len(onchain.deleted))
	}
}

func TestRollForwardIndexesButDoesNotPublishWithWrongSigner(t *testing.T) {
	author := newTestIdentity(t, 2)
	otherSigner := newTestIdentity(t, 3)
	proposal, uri, hash := testDraft(t, author.address)
	proposals := &fakeProposalStore{proposal: proposal}
	onchain := &fakeOnchainStore{}
	handler := Handler{
		logger:    zerolog.Nop(),
		onchain:   onchain,
		proposals: proposals,
	}

	if err := handler.rollForward(context.Background(), newPublicationTransaction(uri, hash, otherSigner), 10, 0); err != nil {
		t.Fatalf("rollForward() error = %v", err)
	}
	if proposals.published != 0 || !proposals.proposal.IsDraft {
		t.Fatal("wrong signer published the proposal")
	}
	if len(onchain.upserted) != 1 || onchain.upserted[0].ProposalID != "" {
		t.Fatal("unverified reference should be indexed without a proposal link")
	}
}

func TestRollForwardIndexesButDoesNotPublishStaleMetadata(t *testing.T) {
	author := newTestIdentity(t, 4)
	proposal, uri, _ := testDraft(t, author.address)
	proposals := &fakeProposalStore{proposal: proposal}
	onchain := &fakeOnchainStore{}
	handler := Handler{
		logger:    zerolog.Nop(),
		onchain:   onchain,
		proposals: proposals,
	}

	staleHash := strings.Repeat("0", 64)
	if err := handler.rollForward(context.Background(), newPublicationTransaction(uri, staleHash, author), 10, 0); err != nil {
		t.Fatalf("rollForward() error = %v", err)
	}
	if proposals.published != 0 || !proposals.proposal.IsDraft {
		t.Fatal("stale metadata hash published the proposal")
	}
	if len(onchain.upserted) != 1 || onchain.upserted[0].ProposalID != "" {
		t.Fatal("stale reference should be indexed without a proposal link")
	}
}
