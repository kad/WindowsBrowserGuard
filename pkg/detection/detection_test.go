package detection

import (
	"slices"
	"testing"

	"golang.org/x/sys/windows"
)

func TestBlockFirefoxForcedInstalls(t *testing.T) {
	// REG_MULTI_SZ, as written by the Firefox administrative templates.
	var raw []byte
	for _, c := range "{\x00\"*\": {\"installation_mode\": \"allowed\"},\x00" +
		"\"a@b.com\": {\"installation_mode\": \"force_installed\", \"install_url\": \"https://x/a.xpi\"},\x00" +
		"\"keep@b.com\": {\"installation_mode\": \"allowed\"}\x00}\x00\x00" {
		raw = append(raw, byte(c), 0)
	}

	updated, ids, err := BlockFirefoxForcedInstalls(FormatRegValue(windows.REG_MULTI_SZ, raw))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, []string{"a@b.com"}) {
		t.Fatalf("blocked IDs = %v", ids)
	}
	want := `{"*":{"installation_mode":"allowed"},"a@b.com":{"installation_mode":"blocked"},"keep@b.com":{"installation_mode":"allowed"}}`
	if updated != want {
		t.Fatalf("updated = %s", updated)
	}

	if _, again, err := BlockFirefoxForcedInstalls(updated); err != nil || len(again) != 0 {
		t.Fatalf("second pass: ids=%v err=%v", again, err)
	}
}
