package buffer

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMediaBufferStoreLoadDiscard(t *testing.T) {
	dir := t.TempDir()
	// Leave an orphan .part file to confirm cleanup on open.
	_ = os.WriteFile(filepath.Join(dir, "0123456789abcdef0123456789abcdef.part"), []byte("tmp"), 0o600)

	mb, err := New(dir, 100, "1080p60", 1024*1024, 60)
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	t0 := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	initData := []byte("INIT")
	segData := []byte("MEDIA_DATA_12345")

	row, err := mb.Store(t0, 2.0, 1, false, nil, "korean", "llhls", initData, segData)
	if err != nil {
		t.Fatalf("Store failed: %v", err)
	}
	gotInit, gotMedia, err := mb.Load(row)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !bytes.Equal(gotInit, initData) || !bytes.Equal(gotMedia, segData) {
		t.Fatalf("payload mismatch")
	}

	// Corrupt payload should fail SHA-256 check.
	binPath := filepath.Join(dir, row.Key+".bin")
	_ = os.WriteFile(binPath, []byte("INITMEDIA_DATA_1234X"), 0o600)
	if _, _, err := mb.Load(row); err == nil {
		t.Fatalf("expected checksum error on corrupted payload")
	}

	mb.DiscardBefore(t0.Add(2 * time.Second))
	if len(mb.Entries()) != 0 {
		t.Fatalf("expected empty entries after DiscardBefore")
	}
	if mb.CanStore(t0, 2.0) {
		t.Fatalf("expected already_output rejection before cutoff")
	}
}
