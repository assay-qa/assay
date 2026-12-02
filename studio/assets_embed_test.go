//go:build embed_studio

package studioassets

import (
	"io"
	"strings"
	"testing"
)

func TestEmbeddedStudioDistServesIndexHTML(t *testing.T) {
	fsys := DistFS()
	if fsys == nil {
		t.Fatal("expected non-nil embedded Studio FS with -tags embed_studio")
	}
	f, err := fsys.Open("index.html")
	if err != nil {
		t.Fatalf("open embedded index.html: %v", err)
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read embedded index.html: %v", err)
	}
	if !strings.Contains(string(raw), "Assay Authoring Studio") {
		t.Fatalf("unexpected embedded index.html contents:\n%s", string(raw))
	}
}
