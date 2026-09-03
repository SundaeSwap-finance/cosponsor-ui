// Package proposalmetadata renders the byte-stable CIP-108 document used by
// both the API and the on-chain publication indexer.
package proposalmetadata

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"golang.org/x/crypto/blake2b"
)

// Content is the authored subset of a proposal included in its CIP-108
// metadata document.
type Content struct {
	Title      string
	Abstract   string
	Motivation string
	Rationale  string
}

// cip108Context is fixed so rendering the same proposal remains byte-stable.
var cip108Context = json.RawMessage(`{
    "@language": "en-us",
    "CIP100": "https://github.com/cardano-foundation/CIPs/blob/master/CIP-0100/README.md#",
    "CIP108": "https://github.com/cardano-foundation/CIPs/blob/master/CIP-0108/README.md#",
    "hashAlgorithm": "CIP100:hashAlgorithm",
    "body": {
      "@id": "CIP108:body",
      "@context": {
        "references": {
          "@id": "CIP108:references",
          "@container": "@set",
          "@context": {
            "GovernanceMetadata": "CIP100:GovernanceMetadataReference",
            "Other": "CIP100:OtherReference",
            "label": "CIP100:reference-label",
            "uri": "CIP100:reference-uri"
          }
        },
        "title": "CIP108:title",
        "abstract": "CIP108:abstract",
        "motivation": "CIP108:motivation",
        "rationale": "CIP108:rationale"
      }
    },
    "authors": {
      "@id": "CIP100:authors",
      "@container": "@set",
      "@context": {
        "name": "http://xmlns.com/foaf/0.1/name"
      }
    }
  }`)

type body struct {
	Title      string `json:"title"`
	Abstract   string `json:"abstract"`
	Motivation string `json:"motivation"`
	Rationale  string `json:"rationale"`
}

type document struct {
	Context       json.RawMessage `json:"@context"`
	HashAlgorithm string          `json:"hashAlgorithm"`
	Authors       []any           `json:"authors"`
	Body          body            `json:"body"`
}

// Render returns the exact bytes served from metadata.jsonld and their
// blake2b-256 digest. Keep this function deterministic: the digest is committed
// to on chain when the proposal is published and later when it is submitted.
func Render(content Content) ([]byte, string, error) {
	title := content.Title
	if runes := []rune(title); len(runes) > 80 {
		title = string(runes[:80])
	}

	doc := document{
		Context:       cip108Context,
		HashAlgorithm: "blake2b-256",
		Authors:       []any{},
		Body: body{
			Title:      title,
			Abstract:   content.Abstract,
			Motivation: content.Motivation,
			Rationale:  content.Rationale,
		},
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, "", fmt.Errorf("render proposal metadata: %w", err)
	}
	out = append(out, '\n')
	sum := blake2b.Sum256(out)
	return out, hex.EncodeToString(sum[:]), nil
}

// URL returns the canonical API URL for a proposal's metadata document.
func URL(apiBaseURL, proposalID string) string {
	return fmt.Sprintf(
		"%s/proposals/%s/metadata.jsonld",
		strings.TrimRight(apiBaseURL, "/"),
		proposalID,
	)
}

// ProposalIDFromURL extracts the proposal ID from the metadata resource path.
// The origin is intentionally not constrained: publication is authorized by
// the proposal author's transaction signature, not by where the metadata is
// hosted or which client assembled the transaction.
func ProposalIDFromURL(rawURL string) (string, bool) {
	parsed, err := url.Parse(rawURL)
	if err != nil || !parsed.IsAbs() || parsed.Host == "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", false
	}

	const (
		prefix = "/proposals/"
		suffix = "/metadata.jsonld"
	)
	path := parsed.EscapedPath()
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return "", false
	}

	proposalID := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	if proposalID == "" || strings.Contains(proposalID, "/") {
		return "", false
	}
	return proposalID, true
}
