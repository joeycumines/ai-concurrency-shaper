package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestInitEnvelopeKeyFileReportsRenameFailure proves that when the filesystem
// has no hard links and the rename fallback fails too, the error carries both
// causes: the rename is the one an operator can act on.
func TestInitEnvelopeKeyFileReportsRenameFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "envelope.key")
	keys, err := initEnvelopeKeyFileWithLink(path, func(_, newname string) error {
		// A directory at the destination makes the rename fail.
		if err := os.Mkdir(newname, 0o700); err != nil {
			t.Fatal(err)
		}
		return errors.ErrUnsupported
	})
	if keys != nil || !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("init = %d keys, %v; want the link failure", len(keys), err)
	}
	var rename *os.LinkError
	if !errors.As(err, &rename) {
		t.Fatalf("init error = %v, want the rename failure too", err)
	}
}
