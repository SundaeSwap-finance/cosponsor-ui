package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/SundaeSwap-finance/cosponsor-ui/backend/dao/onchaindao"
	"github.com/SundaeSwap-finance/cosponsor-ui/backend/dao/proposaldao"
	"github.com/SundaeSwap-finance/cosponsor-ui/backend/shared/cip184"
	"github.com/SundaeSwap-finance/cosponsor-ui/backend/shared/proposalmetadata"
	sundaecli "github.com/SundaeSwap-finance/sundae-go-utils/sundae-cli"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/gofrs/uuid"
	"github.com/rs/zerolog"
)

const maxMetadataTextBytes = 64

type onchainStore interface {
	Upsert(context.Context, *onchaindao.AnchoredDocument) error
	Delete(context.Context, string) error
}

type proposalStore interface {
	GetConsistent(context.Context, string) (proposaldao.Proposal, error)
	MarkPublished(context.Context, string, string, uint64) error
	RevertPublication(context.Context, string, string, uint64) error
}

// Handler is the sync-v2-consumer callback bundle for governance metadata at
// label 1694. In addition to indexing documents, a {uri, hash} reference signed
// by its proposal's author promotes that stored draft.
type Handler struct {
	logger    zerolog.Logger
	onchain   onchainStore
	proposals proposalStore
}

// rollForward is called once per transaction as the chain advances.
func (h *Handler) rollForward(ctx context.Context, tx ledger.Transaction, slot uint64, _ int) error {
	docs := extractCIP184Documents(tx)
	if len(docs) == 0 {
		return nil
	}
	for _, doc := range docs {
		doc.Slot = slot

		proposalID, isPublication, err := h.validatePublication(ctx, tx, doc)
		if err != nil {
			return err
		}

		if sundaecli.CommonOpts.Dry {
			h.logger.Info().
				Str("tx", doc.TxHash).
				Uint64("slot", slot).
				Str("@type", doc.DocType).
				Str("proposal_id", proposalID).
				Bool("publishes_proposal", isPublication).
				Msg("would index governance metadata")
			continue
		}

		if isPublication {
			if err := h.proposals.MarkPublished(ctx, proposalID, doc.TxHash, slot); err != nil {
				if errors.Is(err, proposaldao.ErrPublicationConflict) {
					h.logger.Warn().Err(err).
						Str("tx", doc.TxHash).
						Str("proposal_id", proposalID).
						Msg("publication did not transition proposal")
					isPublication = false
				} else {
					return err
				}
			}
		}
		if isPublication {
			doc.ProposalID = proposalID
			doc.SubjectKey = proposalID
			doc.SubjectType = "Proposal"
		}

		if err := h.onchain.Upsert(ctx, &doc); err != nil {
			h.logger.Error().Err(err).Str("anchor", doc.AnchorRef).Msg("failed to persist on-chain document")
			return err
		}
		h.logger.Info().
			Str("anchor", doc.AnchorRef).
			Str("@type", doc.DocType).
			Str("proposal_id", doc.ProposalID).
			Msg("indexed governance metadata")
	}
	return nil
}

// rollBack is called when the upstream sync replays a fork; the indexer must
// undo both the indexed document and any publication transition caused by it.
func (h *Handler) rollBack(ctx context.Context, tx ledger.Transaction, slot uint64) error {
	docs := extractCIP184Documents(tx)
	if len(docs) == 0 {
		return nil
	}
	for _, doc := range docs {
		proposalID, _ := publicationProposalID(doc.ReferenceURI)
		if sundaecli.CommonOpts.Dry {
			h.logger.Info().
				Str("anchor", doc.AnchorRef).
				Str("proposal_id", proposalID).
				Msg("would roll back governance metadata")
			continue
		}
		if proposalID != "" {
			if err := h.proposals.RevertPublication(ctx, proposalID, doc.TxHash, slot); err != nil {
				return err
			}
		}
		if err := h.onchain.Delete(ctx, doc.AnchorRef); err != nil {
			h.logger.Error().Err(err).Str("anchor", doc.AnchorRef).Msg("failed to delete on-chain document")
			return err
		}
	}
	return nil
}

// extractCIP184Documents pulls every CIP-184-shaped JSON document
// out of a transaction's auxiliary metadata.
//
// We look at metadatum label 1694 (per CIP-100 / CIP-184). The
// returned slice is empty whenever the transaction either has no
// auxiliary data or carries an unrelated label.
//
// The metadatum payload can either be the inlined JSON-LD document
// or a `{uri, hash}` reference; we record the reference verbatim
// and leave dereferencing the URI to a separate fetcher. Tooling
// reading these rows can identify the two cases by inspecting
// `external` and `raw_document`.
func extractCIP184Documents(tx ledger.Transaction) []onchaindao.AnchoredDocument {
	meta := tx.Metadata()
	if meta == nil {
		return nil
	}
	raw, ok := metadatumForLabel(meta, cip184.MetadataLabel1694)
	if !ok {
		return nil
	}

	txHash := tx.Hash().String()
	jsonBytes, err := metadatumToJSON(raw)
	if err != nil {
		return nil
	}

	// Two shapes are common at label 1694:
	//   1. An inlined CIP-100 document — has @type / body.
	//   2. A {uri, hash} reference to a doc hosted elsewhere.
	// Try (1) first; fall back to (2).
	if docs := decodeInlineDocuments(jsonBytes, txHash); len(docs) > 0 {
		return docs
	}
	if ref := decodeReference(raw, jsonBytes, txHash); ref != nil {
		return []onchaindao.AnchoredDocument{*ref}
	}
	return nil
}

// decodeInlineDocuments handles the inlined case. The metadatum's
// JSON can either be a single CIP-184 document or an array of them
// (CIP-100 permits both).
func decodeInlineDocuments(jsonBytes []byte, txHash string) []onchaindao.AnchoredDocument {
	var single cip184.Document
	if err := json.Unmarshal(jsonBytes, &single); err == nil && single.Type != "" {
		return []onchaindao.AnchoredDocument{
			documentToRow(single, jsonBytes, txHash, 0, false),
		}
	}
	var many []cip184.Document
	if err := json.Unmarshal(jsonBytes, &many); err == nil {
		out := make([]onchaindao.AnchoredDocument, 0, len(many))
		for i, doc := range many {
			if doc.Type == "" {
				continue
			}
			docBytes, _ := json.Marshal(doc)
			out = append(out, documentToRow(doc, docBytes, txHash, i, false))
		}
		return out
	}
	return nil
}

// decodeReference handles the {uri, hash} case. Cardano text metadatum is
// limited to 64 bytes, so canonical API URLs are represented as a list of
// contiguous text chunks. A single text value remains valid for shorter URLs.
func decodeReference(raw common.TransactionMetadatum, jsonBytes []byte, txHash string) *onchaindao.AnchoredDocument {
	metadataMap, ok := raw.(common.MetaMap)
	if !ok || len(metadataMap.Pairs) != 2 {
		return nil
	}

	var uri, hash string
	for _, pair := range metadataMap.Pairs {
		key, ok := pair.Key.(common.MetaText)
		if !ok {
			return nil
		}
		switch key.Value {
		case "uri":
			if uri != "" {
				return nil
			}
			uri, ok = decodeTextChunks(pair.Value)
		case "hash":
			if hash != "" {
				return nil
			}
			value, isText := pair.Value.(common.MetaText)
			ok = isText && len([]byte(value.Value)) <= maxMetadataTextBytes
			if ok {
				hash = value.Value
			}
		default:
			return nil
		}
		if !ok {
			return nil
		}
	}
	if uri == "" || hash == "" {
		return nil
	}

	return &onchaindao.AnchoredDocument{
		AnchorRef:     fmt.Sprintf("%s#%d", txHash, cip184.MetadataLabel1694),
		TxHash:        txHash,
		ReferenceURI:  uri,
		ReferenceHash: hash,
		RawDocument:   string(jsonBytes),
		External:      true,
	}
}

func decodeTextChunks(value common.TransactionMetadatum) (string, bool) {
	if text, ok := value.(common.MetaText); ok {
		return text.Value, text.Value != "" && len([]byte(text.Value)) <= maxMetadataTextBytes
	}

	list, ok := value.(common.MetaList)
	if !ok || len(list.Items) < 2 {
		return "", false
	}
	var joined strings.Builder
	for i, item := range list.Items {
		text, ok := item.(common.MetaText)
		if !ok {
			return "", false
		}
		chunkLength := len([]byte(text.Value))
		if chunkLength == 0 || chunkLength > maxMetadataTextBytes {
			return "", false
		}
		if i < len(list.Items)-1 && chunkLength != maxMetadataTextBytes {
			return "", false
		}
		joined.WriteString(text.Value)
	}
	return joined.String(), true
}

// validatePublication determines whether an external governance-metadata
// reference is an authorized publication of an existing proposal draft. Data
// that does not satisfy the publication contract is still indexed normally.
func (h *Handler) validatePublication(
	ctx context.Context,
	tx ledger.Transaction,
	doc onchaindao.AnchoredDocument,
) (string, bool, error) {
	if h.proposals == nil || doc.ReferenceURI == "" || doc.ReferenceHash == "" {
		return "", false, nil
	}

	proposalID, ok := publicationProposalID(doc.ReferenceURI)
	if !ok {
		return "", false, nil
	}

	proposal, err := h.proposals.GetConsistent(ctx, proposalID)
	if errors.Is(err, proposaldao.ErrNotFound) {
		h.logger.Warn().
			Str("tx", doc.TxHash).
			Str("proposal_id", proposalID).
			Msg("publication references an unknown proposal")
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("load proposal %s for publication: %w", proposalID, err)
	}

	_, expectedHash, err := proposalmetadata.Render(proposalmetadata.Content{
		Title:      proposal.Name,
		Abstract:   proposal.Abstract,
		Motivation: proposal.Motivation,
		Rationale:  proposal.Rationale,
	})
	if err != nil {
		return "", false, err
	}
	publishedHash, ok := normalizeMetadataHash(doc.ReferenceHash)
	if !ok || publishedHash != expectedHash {
		h.logger.Warn().
			Str("tx", doc.TxHash).
			Str("proposal_id", proposalID).
			Msg("publication metadata hash does not match the current draft")
		return "", false, nil
	}

	if err := verifyAuthorSignature(tx, proposal.UserID); err != nil {
		h.logger.Warn().Err(err).
			Str("tx", doc.TxHash).
			Str("proposal_id", proposalID).
			Msg("proposal publication was not signed by its author")
		return "", false, nil
	}
	if proposal.IsSubmitted {
		return "", false, nil
	}
	if !proposal.IsDraft && proposal.PublicationTxHash != doc.TxHash {
		return "", false, nil
	}
	return proposalID, true, nil
}

func publicationProposalID(metadataURL string) (string, bool) {
	proposalID, ok := proposalmetadata.ProposalIDFromURL(metadataURL)
	if !ok {
		return "", false
	}
	if _, err := uuid.FromString(proposalID); err != nil {
		return "", false
	}
	return proposalID, true
}

func normalizeMetadataHash(value string) (string, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	decoded, err := hex.DecodeString(value)
	return value, err == nil && len(decoded) == 32
}

// verifyAuthorSignature requires the proposal author's payment key both in the
// transaction's explicit required-signers set and in a valid vkey witness.
func verifyAuthorSignature(tx ledger.Transaction, authorAddress string) error {
	if !tx.IsValid() {
		return errors.New("transaction is not valid")
	}
	address, err := common.NewAddress(authorAddress)
	if err != nil {
		return fmt.Errorf("parse author address: %w", err)
	}
	payment, ok := address.PayloadPayload().(common.AddressPayloadKeyHash)
	if !ok {
		return errors.New("author address does not use a payment key")
	}

	required := slices.Contains(tx.RequiredSigners(), payment.Hash)
	if !required {
		return errors.New("author payment key is not an explicit required signer")
	}

	witnesses := tx.Witnesses()
	if witnesses == nil {
		return errors.New("transaction has no vkey witnesses")
	}
	txHash := tx.Hash()
	for _, witness := range witnesses.Vkey() {
		if common.Blake2b224Hash(witness.Vkey) != payment.Hash {
			continue
		}
		if err := common.VerifyVKeySignature(witness.Vkey, witness.Signature, txHash[:]); err == nil {
			return nil
		}
	}
	return errors.New("author payment-key witness is missing or invalid")
}

// documentToRow projects a decoded CIP-184 document into the
// storage row shape. `seq` distinguishes multiple documents anchored
// in the same transaction.
func documentToRow(doc cip184.Document, raw []byte, txHash string, seq int, external bool) onchaindao.AnchoredDocument {
	anchorRef := fmt.Sprintf("%s#%d", txHash, cip184.MetadataLabel1694)
	if seq > 0 {
		anchorRef += ":" + strconv.Itoa(seq)
	}

	subjectKey, subjectType := extractSubject(doc)

	return onchaindao.AnchoredDocument{
		AnchorRef:   anchorRef,
		TxHash:      txHash,
		DocType:     doc.Type,
		SubjectKey:  subjectKey,
		SubjectType: subjectType,
		RawDocument: string(raw),
		External:    external,
	}
}

// extractSubject decodes the document's body just far enough to
// pull out subject.actionId/uri for the BySubject index. Drafts
// don't have a subject; we return empty strings in that case.
func extractSubject(doc cip184.Document) (string, string) {
	body, err := doc.ParsedBody()
	if err != nil || body == nil {
		return "", ""
	}
	switch b := body.(type) {
	case *cip184.FeedbackBody:
		return subjectKey(b.Subject), b.Subject.Type
	case *cip184.AddendumBody:
		return subjectKey(b.Subject), b.Subject.Type
	}
	return "", ""
}

func subjectKey(s cip184.Subject) string {
	if s.ActionID != "" {
		return s.ActionID
	}
	return s.URI
}

// metadatumForLabel returns the metadatum stored at the given
// CIP-100 label within a transaction's top-level metadata map.
// Returns ok=false when the metadata isn't a map or the label is
// absent.
func metadatumForLabel(metadata common.TransactionMetadatum, label uint64) (common.TransactionMetadatum, bool) {
	m, ok := metadata.(common.MetaMap)
	if !ok {
		return nil, false
	}
	for _, pair := range m.Pairs {
		key, ok := pair.Key.(common.MetaInt)
		if !ok || key.Value == nil || !key.Value.IsUint64() {
			continue
		}
		if key.Value.Uint64() == label {
			return pair.Value, true
		}
	}
	return nil, false
}

// metadatumToJSON renders a decoded CBOR metadatum back as JSON.
// CIP-100 already constrains the metadatum to a JSON-encodable
// shape, so projecting it onto plain Go values and marshaling is
// sufficient.
func metadatumToJSON(m common.TransactionMetadatum) ([]byte, error) {
	return json.Marshal(metadatumToValue(m))
}

// metadatumToValue projects gouroboros' structured metadatum tree
// onto the plain map/slice/scalar values that encoding/json knows
// how to render.
func metadatumToValue(m common.TransactionMetadatum) any {
	switch v := m.(type) {
	case common.MetaInt:
		if v.Value == nil {
			return nil
		}
		if v.Value.IsInt64() {
			return v.Value.Int64()
		}
		return v.Value
	case common.MetaText:
		return v.Value
	case common.MetaBytes:
		return v.Value
	case common.MetaList:
		out := make([]any, len(v.Items))
		for i, item := range v.Items {
			out[i] = metadatumToValue(item)
		}
		return out
	case common.MetaMap:
		out := make(map[string]any, len(v.Pairs))
		for _, pair := range v.Pairs {
			out[metadatumKeyString(pair.Key)] = metadatumToValue(pair.Value)
		}
		return out
	}
	return nil
}

// metadatumKeyString renders a metadatum used as a map key into the
// string key a JSON object requires. CIP-184 documents key on text,
// but we handle int and byte keys defensively.
func metadatumKeyString(k common.TransactionMetadatum) string {
	switch v := k.(type) {
	case common.MetaText:
		return v.Value
	case common.MetaInt:
		if v.Value != nil {
			return v.Value.String()
		}
	case common.MetaBytes:
		return string(v.Value)
	}
	return ""
}
