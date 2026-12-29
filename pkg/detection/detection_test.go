package detection

import (
	"slices"
	"testing"

	"golang.org/x/sys/windows"
)

func TestChromiumForcedSettings(t *testing.T) {
	const id, other = "dmpgopmhgecgfpbiphgfobeaeaodaidj", "ddkjiahejlhfcafbddmgiahcphecmpfh"
	forced := `{"installation_mode":"force_installed"}`
	normal := `{"installation_mode":"normal_installed"}`
	allowed := `{"installation_mode":"allowed"}`

	for _, tc := range []struct {
		path, data, deleteKey, remaining string
		ids                              []string
	}{
		{path: `Google\Chrome\ExtensionSettings\` + id, data: forced, ids: []string{id}},
		{path: `Google\Chrome\ExtensionSettings\` + other, data: normal, ids: []string{other}},
		{path: `Google\Chrome\ExtensionSettings\` + other, data: allowed},
		{path: `Google\Chrome\ExtensionSettings\` + id + `\installation_mode`, data: "force_installed",
			deleteKey: `Google\Chrome\ExtensionSettings\` + id, ids: []string{id}},
		{path: `Google\Chrome\ExtensionSettings`, data: `{"` + id + `":` + forced + `,"` + other + `":` + allowed + `}`,
			remaining: `{"` + other + `":` + allowed + `}`, ids: []string{id}},
		{path: `Mozilla\Firefox\ExtensionSettings\a@b.com`, data: forced},
		{path: `Google\Chrome\PolicyListMultipleSourceMergeList\1`, data: "ExtensionSettings"},
	} {
		got, err := ChromiumForcedSettings(tc.path, tc.data)
		if err != nil {
			t.Fatalf("%s: %v", tc.path, err)
		}
		if !slices.Equal(got.IDs, tc.ids) || got.DeleteKey != tc.deleteKey || got.Remaining != tc.remaining {
			t.Errorf("%s: got %+v", tc.path, got)
		}
		if len(tc.ids) > 0 && got.BrowserPath != `Google\Chrome` {
			t.Errorf("%s: browser path %q", tc.path, got.BrowserPath)
		}
	}
}

func TestNormalInstallExceptions(t *testing.T) {
	const id = "ddkjiahejlhfcafbddmgiahcphecmpfh"
	SetNormalInstallExceptions([]string{id})
	defer SetNormalInstallExceptions(nil)

	for mode, want := range map[string]int{"normal_installed": 0, "force_installed": 1} {
		got, err := ChromiumForcedSettings(`Google\Chrome\ExtensionSettings\`+id, `{"installation_mode":"`+mode+`"}`)
		if err != nil || len(got.IDs) != want {
			t.Errorf("%s: ids=%v err=%v", mode, got.IDs, err)
		}
	}
}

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
