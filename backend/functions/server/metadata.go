package main

import (
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/SundaeSwap-finance/cosponsor-ui/backend/dao/proposaldao"
	"github.com/SundaeSwap-finance/cosponsor-ui/backend/shared/proposalmetadata"
	"github.com/go-chi/chi/v5"
)

// GET /proposals/{id}/metadata.jsonld — CIP-108 governance metadata generated
// from the proposal's own content. The frontend bakes this URL plus the
// blake2b-256 of the EXACT served bytes into the proposal's on-chain anchor
// at first pledge, so explorers (adastat, gov.tools) can fetch + verify it.
//
// DETERMINISM CONTRACT: the anchor hash is immutable once pledged/submitted.
// This generator must therefore be byte-stable for unchanged content —
// struct-ordered json.MarshalIndent, no timestamps, no map iteration. Editing
// a proposal's name/abstract/... after its pool exists breaks hash
// verification for that pool's anchor (the on-chain hash captures the OLD
// content); that is inherent to content-addressed anchors, not a bug here.

// apiPublicBaseURL is the absolute origin baked into anchor URLs. The
// on-chain anchor must be absolute and stable across deploys.
func apiPublicBaseURL() string {
	if v := os.Getenv("API_PUBLIC_BASE_URL"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "https://api.cosponsor.preview.sundae.fi"
}

func metadataURLFor(proposalID string) string {
	return proposalmetadata.URL(apiPublicBaseURL(), proposalID)
}

// buildProposalMetadata renders the CIP-108 document and its blake2b-256
// (hex) over the exact bytes served by the handler below.
func buildProposalMetadata(p proposaldao.Proposal) ([]byte, string, error) {
	return proposalmetadata.Render(proposalmetadata.Content{
		Title:      p.Name,
		Abstract:   p.Abstract,
		Motivation: p.Motivation,
		Rationale:  p.Rationale,
	})
}

// resolveProposalForMetadata loads a stored proposal, falling back to the
// synthetic demo entries (which exist only in the list injection, not the
// store).
func (h *handlerDeps) resolveProposalForMetadata(r *http.Request, id string) (proposaldao.Proposal, error) {
	p, err := h.proposals.Get(r.Context(), id)
	if err == nil {
		return p, nil
	}
	if errors.Is(err, proposaldao.ErrNotFound) && demoProposalsEnabled() {
		if demo, ok := demoProposalByID(id); ok {
			return demo, nil
		}
	}
	return proposaldao.Proposal{}, err
}

func (h *handlerDeps) getProposalMetadata(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "id required")
		return
	}
	p, err := h.resolveProposalForMetadata(r, id)
	if errors.Is(err, proposaldao.ErrNotFound) {
		writeError(w, http.StatusNotFound, "proposal not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load proposal")
		return
	}
	body, _, err := buildProposalMetadata(p)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to render metadata")
		return
	}
	// Byte-exact write — the anchor hash is over these bytes verbatim.
	w.Header().Set("Content-Type", "application/ld+json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
