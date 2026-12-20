package wad

import "testing"

func TestInspectMinimalPWAD(t *testing.T) {
	raw := BuildMinimalPWAD(map[string][]byte{
		"E1M1":     nil,
		"MAP01":    nil,
		"GAMECONF": []byte(`{"type":"gameconf","version":"1.0.0"}`),
	})
	info, err := Inspect(raw)
	if err != nil {
		t.Fatalf("Inspect valid PWAD failed: %v", err)
	}
	if info.Type != "PWAD" || info.LumpCount != 3 || len(info.Maps) != 2 || info.Maps[0] != "E1M1" || info.Maps[1] != "MAP01" {
		t.Fatalf("unexpected info: %+v", info)
	}
	if len(info.SHA256) != 64 || len(info.MD5) != 32 {
		t.Fatalf("unexpected hashes: sha256=%q md5=%q", info.SHA256, info.MD5)
	}
}

func TestInspectRejectsInvalid(t *testing.T) {
	if _, err := Inspect([]byte("short")); err != ErrTooSmall {
		t.Fatalf("got %v, want ErrTooSmall", err)
	}
	if _, err := Inspect([]byte("NOPE123456789012")); err != ErrBadMagic {
		t.Fatalf("got %v, want ErrBadMagic", err)
	}
}
