package proposalmetadata

import (
	"encoding/hex"
	"encoding/json"
	"testing"
)

func TestProposalIDFromURL(t *testing.T) {
	const (
		base = "https://api.cosponsor.preview.sundae.fi"
		id   = "550e8400-e29b-41d4-a716-446655440000"
	)

	tests := []struct {
		name string
		url  string
		want string
		ok   bool
	}{
		{name: "API URL", url: URL(base, id), want: id, ok: true},
		{name: "alternate origin", url: "https://example.com/proposals/" + id + "/metadata.jsonld", want: id, ok: true},
		{name: "nested id", url: base + "/proposals/a/b/metadata.jsonld"},
		{name: "query string", url: URL(base, id) + "?version=1"},
		{name: "fragment", url: URL(base, id) + "#body"},
		{name: "relative URL", url: "/proposals/" + id + "/metadata.jsonld"},
		{name: "empty id", url: base + "/proposals//metadata.jsonld"},
		{name: "wrong resource", url: base + "/proposals/" + id},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ProposalIDFromURL(tt.url)
			if ok != tt.ok || got != tt.want {
				t.Fatalf("ProposalIDFromURL() = (%q, %v), want (%q, %v)", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestRenderIsDeterministicAndHashesExactBytes(t *testing.T) {
	content := Content{
		Title:      "A proposal",
		Abstract:   "Summary",
		Motivation: "Why",
		Rationale:  "How",
	}

	first, firstHash, err := Render(content)
	if err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	second, secondHash, err := Render(content)
	if err != nil {
		t.Fatalf("Render() second error = %v", err)
	}
	if string(first) != string(second) || firstHash != secondHash {
		t.Fatal("Render() is not deterministic")
	}
	if len(first) == 0 || first[len(first)-1] != '\n' {
		t.Fatal("Render() output must end in a newline")
	}
	decodedHash, err := hex.DecodeString(firstHash)
	if err != nil || len(decodedHash) != 32 {
		t.Fatalf("Render() hash = %q, want a 32-byte hex digest", firstHash)
	}

	var rendered struct {
		Body struct {
			Title string `json:"title"`
		} `json:"body"`
	}
	if err := json.Unmarshal(first, &rendered); err != nil {
		t.Fatalf("Render() returned invalid JSON: %v", err)
	}
	if rendered.Body.Title != content.Title {
		t.Fatalf("rendered title = %q, want %q", rendered.Body.Title, content.Title)
	}
}

func TestRenderTruncatesTitleByRune(t *testing.T) {
	content := Content{Title: string(make([]rune, 0))}
	for range 81 {
		content.Title += "é"
	}

	raw, _, err := Render(content)
	if err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	var rendered struct {
		Body struct {
			Title string `json:"title"`
		} `json:"body"`
	}
	if err := json.Unmarshal(raw, &rendered); err != nil {
		t.Fatalf("Render() returned invalid JSON: %v", err)
	}
	if got := len([]rune(rendered.Body.Title)); got != 80 {
		t.Fatalf("rendered title has %d runes, want 80", got)
	}
}
