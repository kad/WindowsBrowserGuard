package detection

import (
	"encoding/json"
	"fmt"
	"strings"
	"syscall"
	"unicode/utf16"

	"golang.org/x/sys/windows"

	"github.com/kad/WindowsBrowserGuard/pkg/pathutils"
)

// ============================================================================
// DETECTION LOGIC - Pure functions for parsing and detection (no registry I/O)
// ============================================================================

// SanitizeExtensionID trims whitespace and validates that the string is safe
// to use as a Firefox extension ID in a registry path. Returns empty string
// for empty IDs and IDs containing NUL bytes or path separators.
func SanitizeExtensionID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || strings.ContainsRune(id, '\x00') {
		return ""
	}
	if strings.ContainsAny(id, "\\/") {
		return ""
	}
	return id
}

// ExtractExtensionIDFromValue extracts the extension ID from a forcelist value
// Format: "extensionid;https://update-url"
func ExtractExtensionIDFromValue(value string) string {
	// Extension ID is the string before the first ';'
	idx := strings.Index(value, ";")
	if idx >= 0 {
		return strings.TrimSpace(value[:idx])
	}
	return strings.TrimSpace(value)
}

// FormatRegValue formats a registry value based on its type
func FormatRegValue(valueType uint32, data []byte) string {
	switch valueType {
	case windows.REG_SZ, windows.REG_EXPAND_SZ:
		if len(data) < 2 {
			return ""
		}
		u16 := make([]uint16, len(data)/2)
		for i := 0; i < len(u16); i++ {
			u16[i] = uint16(data[i*2]) | uint16(data[i*2+1])<<8
		}
		return syscall.UTF16ToString(u16)
	case windows.REG_DWORD:
		if len(data) >= 4 {
			return fmt.Sprintf("0x%08x", uint32(data[0])|uint32(data[1])<<8|uint32(data[2])<<16|uint32(data[3])<<24)
		}
	case windows.REG_QWORD:
		if len(data) >= 8 {
			return fmt.Sprintf("0x%016x", uint64(data[0])|uint64(data[1])<<8|uint64(data[2])<<16|uint64(data[3])<<24|
				uint64(data[4])<<32|uint64(data[5])<<40|uint64(data[6])<<48|uint64(data[7])<<56)
		}
	case windows.REG_MULTI_SZ:
		u16 := make([]uint16, len(data)/2)
		for i := range u16 {
			u16[i] = uint16(data[i*2]) | uint16(data[i*2+1])<<8
		}
		return strings.TrimRight(string(utf16.Decode(u16)), "\x00")
	case windows.REG_BINARY:
		return fmt.Sprintf("%d bytes", len(data))
	}
	return fmt.Sprintf("Unknown type %d", valueType)
}

// IsFirefoxExtensionSettingsJSON reports whether path is the Firefox
// ExtensionSettings value that holds the whole policy as a JSON document.
func IsFirefoxExtensionSettingsJSON(path string) bool {
	parts := pathutils.SplitPath(path)
	n := len(parts)
	return n >= 2 && strings.EqualFold(parts[n-2], "Firefox") && strings.EqualFold(parts[n-1], "ExtensionSettings")
}

// parseFirefoxSettings decodes the JSON policy. REG_MULTI_SZ data arrives as
// newline-separated lines, which is still valid JSON.
func parseFirefoxSettings(data string) (map[string]json.RawMessage, map[string]string, error) {
	var settings map[string]json.RawMessage
	if err := json.Unmarshal([]byte(strings.ReplaceAll(data, "\x00", "\n")), &settings); err != nil {
		return nil, nil, fmt.Errorf("parsing Firefox ExtensionSettings: %w", err)
	}
	modes := make(map[string]string, len(settings))
	for id, raw := range settings {
		var entry struct {
			Mode string `json:"installation_mode"`
		}
		// "*" is the default rule rather than an extension.
		if id != "*" && json.Unmarshal(raw, &entry) == nil {
			modes[id] = entry.Mode
		}
	}
	return settings, modes, nil
}

// FirefoxBlockedIDs returns the extension IDs blocked by the JSON policy.
func FirefoxBlockedIDs(data string) ([]string, error) {
	_, modes, err := parseFirefoxSettings(data)
	if err != nil {
		return nil, err
	}
	var ids []string
	for id, mode := range modes {
		if mode == "blocked" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// BlockFirefoxForcedInstalls rewrites every force_installed or normal_installed
// entry of the JSON policy to blocked, leaving other entries untouched.
// It returns the new JSON and the IDs that were blocked (none if unchanged).
func BlockFirefoxForcedInstalls(data string) (string, []string, error) {
	settings, modes, err := parseFirefoxSettings(data)
	if err != nil {
		return "", nil, err
	}
	var ids []string
	for id, mode := range modes {
		if IsUnwantedInstall(id, mode) {
			settings[id] = json.RawMessage(`{"installation_mode":"blocked"}`)
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return data, nil, nil
	}
	updated, err := json.Marshal(settings)
	if err != nil {
		return "", nil, fmt.Errorf("encoding Firefox ExtensionSettings: %w", err)
	}
	return string(updated), ids, nil
}

var normalInstallExceptions map[string]bool

// SetNormalInstallExceptions sets the extension IDs that are tolerated when a
// policy installs them as normal_installed. Call it before monitoring starts.
func SetNormalInstallExceptions(ids []string) {
	normalInstallExceptions = make(map[string]bool, len(ids))
	for _, id := range ids {
		normalInstallExceptions[strings.ToLower(strings.TrimSpace(id))] = true
	}
}

// IsUnwantedInstall reports whether an installation_mode pushes the extension in
// a way that must be removed. Exceptions never apply to force_installed.
func IsUnwantedInstall(id, mode string) bool {
	switch mode {
	case "force_installed":
		return true
	case "normal_installed":
		return !normalInstallExceptions[strings.ToLower(id)]
	}
	return false
}

// ForcedSettings describes force_installed and normal_installed entries found
// in a Chromium ExtensionSettings policy and how to remove them.
type ForcedSettings struct {
	BrowserPath string   // browser policy key, e.g. "Google\Chrome"
	IDs         []string // force-installed extension IDs
	DeleteKey   string   // key to delete (subkey layout)
	Remaining   string   // JSON to keep in the value; empty means delete the value
}

// ChromiumForcedSettings inspects one registry value for pushed-install
// entries. All three layouts are recognised: a JSON value named
// ExtensionSettings, a JSON value per ID under the ExtensionSettings key, and
// an installation_mode value under ExtensionSettings\{id}. Firefox is excluded.
func ChromiumForcedSettings(path, data string) (ForcedSettings, error) {
	var found ForcedSettings
	parts := pathutils.SplitPath(path)
	n := len(parts)

	at := -1
	for i := n - 1; i >= 0 && i >= n-3; i-- {
		if strings.EqualFold(parts[i], "ExtensionSettings") {
			at = i
			break
		}
	}
	if at < 0 || pathutils.HasPathComponent(path, "Firefox") {
		return found, nil
	}
	found.BrowserPath = strings.Join(parts[:at], "\\")

	// Entry keys may list several comma-separated IDs.
	addIDs := func(key, mode string) bool {
		added := false
		for _, id := range strings.Split(key, ",") {
			if id = strings.TrimSpace(id); ValidateExtensionID(id) && IsUnwantedInstall(id, mode) {
				found.IDs = append(found.IDs, id)
				added = true
			}
		}
		return added
	}
	modeOf := func(raw []byte) string {
		var entry struct {
			Mode string `json:"installation_mode"`
		}
		if json.Unmarshal(raw, &entry) != nil {
			return ""
		}
		return entry.Mode
	}

	switch n - at {
	case 3:
		if strings.EqualFold(parts[n-1], "installation_mode") && addIDs(parts[at+1], data) {
			found.DeleteKey = strings.Join(parts[:n-1], "\\")
		}
	case 2:
		addIDs(parts[n-1], modeOf([]byte(data)))
	case 1:
		var settings map[string]json.RawMessage
		if err := json.Unmarshal([]byte(strings.ReplaceAll(data, "\x00", "\n")), &settings); err != nil {
			return found, fmt.Errorf("parsing %s: %w", path, err)
		}
		for key, raw := range settings {
			if addIDs(key, modeOf(raw)) {
				delete(settings, key)
			}
		}
		if len(found.IDs) > 0 && len(settings) > 0 {
			remaining, err := json.Marshal(settings)
			if err != nil {
				return found, fmt.Errorf("encoding %s: %w", path, err)
			}
			found.Remaining = string(remaining)
		}
	}
	return found, nil
}

// IsChromeExtensionForcelist checks if a path is a Chrome forcelist path
func IsChromeExtensionForcelist(path string) bool {
	return pathutils.Contains(path, "ExtensionInstallForcelist")
}

// IsFirefoxExtensionSettings checks if a path is a Firefox extension settings path
func IsFirefoxExtensionSettings(path string) bool {
	return pathutils.Contains(path, "Mozilla\\Firefox\\ExtensionSettings") ||
		pathutils.Contains(path, "Firefox\\ExtensionSettings")
}

// IsFirefoxExtensionsInstall checks if a path contains Firefox\Extensions\Install
// as consecutive exact path components (case-insensitive).
func IsFirefoxExtensionsInstall(path string) bool {
	return pathutils.HasPathComponentSequence(path, "Firefox", "Extensions", "Install")
}

// IsFirefoxExtensionsLocked checks if a path contains Firefox\Extensions\Locked
// as consecutive exact path components (case-insensitive).
func IsFirefoxExtensionsLocked(path string) bool {
	return pathutils.HasPathComponentSequence(path, "Firefox", "Extensions", "Locked")
}

// IsFirefoxForcedExtension returns true for any Firefox forced-install policy path
func IsFirefoxForcedExtension(path string) bool {
	return IsFirefoxExtensionSettings(path) ||
		IsFirefoxExtensionsInstall(path) ||
		IsFirefoxExtensionsLocked(path)
}

// IsEdgeExtensionForcelist checks if a path is an Edge forcelist path
func IsEdgeExtensionForcelist(path string) bool {
	return pathutils.Contains(path, "Microsoft\\Edge\\ExtensionInstallForcelist") ||
		pathutils.Contains(path, "Edge\\ExtensionInstallForcelist")
}

// IsChromeExtensionBlocklist checks if a path is a Chrome blocklist path
func IsChromeExtensionBlocklist(path string) bool {
	return pathutils.Contains(path, "ExtensionInstallBlocklist")
}

// IsExtensionSettingsPath checks if a path is an ExtensionSettings path
func IsExtensionSettingsPath(path string) bool {
	return pathutils.Contains(path, "ExtensionSettings")
}

// Is3rdPartyExtensionsPath checks if a path is a 3rdparty extensions path
func Is3rdPartyExtensionsPath(path string) bool {
	return pathutils.Contains(path, "3rdparty\\extensions")
}

// GetBlocklistKeyPath converts a forcelist path to a blocklist path
func GetBlocklistKeyPath(forcelistPath string) string {
	// Replace "ExtensionInstallForcelist" with "ExtensionInstallBlocklist"
	return pathutils.ReplacePathComponent(forcelistPath, "ExtensionInstallForcelist", "ExtensionInstallBlocklist")
}

// GetAllowlistKeyPath converts a forcelist path to an allowlist path
func GetAllowlistKeyPath(forcelistPath string) string {
	// Replace "ExtensionInstallForcelist" with "ExtensionInstallAllowlist"
	return pathutils.ReplacePathComponent(forcelistPath, "ExtensionInstallForcelist", "ExtensionInstallAllowlist")
}

// ExtractFirefoxExtensionID extracts the extension ID from a Firefox extension path
// Path format: Mozilla\Firefox\ExtensionSettings\{extension-id}\installation_mode
func ExtractFirefoxExtensionID(valuePath string) string {
	parts := pathutils.SplitPath(valuePath)

	// Find ExtensionSettings and get the next part (extension ID)
	for i := 0; i < len(parts); i++ {
		if parts[i] == "ExtensionSettings" && i+1 < len(parts) {
			extID := parts[i+1]
			// Extension IDs for Firefox are typically {guid} format or name@domain
			if len(extID) > 0 && (extID[0] == '{' || pathutils.ContainsIgnoreCase(extID, "@")) {
				return extID
			}
		}
	}
	return ""
}

// GetFirefoxExtensionsKeyPath returns the parent key to delete for
// an Extensions\Install or Extensions\Locked value path.
// e.g. "Mozilla\Firefox\Extensions\Install\1" → "Mozilla\Firefox\Extensions\Install"
// Requires the Extensions component to immediately precede Install/Locked.
func GetFirefoxExtensionsKeyPath(valuePath string) string {
	parts := pathutils.SplitPath(valuePath)
	for i := 0; i+1 < len(parts); i++ {
		if strings.EqualFold(parts[i], "Extensions") &&
			(strings.EqualFold(parts[i+1], "Install") || strings.EqualFold(parts[i+1], "Locked")) {
			return strings.Join(parts[:i+2], "\\")
		}
	}
	return ""
}

// GetFirefoxBlocklistPath returns the Firefox blocklist path for an extension ID
func GetFirefoxBlocklistPath(extensionID string) string {
	// Firefox blocklist path: Mozilla\Firefox\ExtensionSettings\{extension-id}\installation_mode
	return "Mozilla\\Firefox\\ExtensionSettings\\" + extensionID
}

// ExtractExtensionIDFromPath extracts extension ID from various path formats
// Supports:
//   - ExtensionSettings\{id}\policy
//   - 3rdparty\extensions\{id}\policy
//   - ExtensionInstallForcelist (ID in value data)
func ExtractExtensionIDFromPath(path string) string {
	// Try Firefox format first
	if IsFirefoxExtensionSettings(path) {
		return ExtractFirefoxExtensionID(path)
	}

	// Try Chrome ExtensionSettings format
	// Path: Google\Chrome\ExtensionSettings\{extension-id}
	if IsExtensionSettingsPath(path) {
		parts := pathutils.SplitPath(path)
		for i := 0; i < len(parts); i++ {
			if parts[i] == "ExtensionSettings" && i+1 < len(parts) {
				return parts[i+1]
			}
		}
	}

	// Try 3rdparty extensions format
	// Path: Google\Chrome\3rdparty\extensions\{extension-id}
	if Is3rdPartyExtensionsPath(path) {
		parts := pathutils.SplitPath(path)
		for i := 0; i < len(parts); i++ {
			if parts[i] == "extensions" && i+1 < len(parts) {
				return parts[i+1]
			}
		}
	}

	return ""
}

// IsExtensionPolicy checks if a path or value represents an extension policy
func IsExtensionPolicy(path string) bool {
	return IsChromeExtensionForcelist(path) ||
		IsFirefoxForcedExtension(path) ||
		IsEdgeExtensionForcelist(path) ||
		IsExtensionSettingsPath(path) ||
		Is3rdPartyExtensionsPath(path)
}

// ShouldBlockPath determines if a registry path should be blocked
func ShouldBlockPath(path string) bool {
	// Block ExtensionInstallForcelist paths for Chrome and Edge
	if pathutils.Contains(path, "ExtensionInstallForcelist") {
		return true
	}

	// Block Firefox forced extension installs via ExtensionSettings
	if IsFirefoxExtensionSettings(path) && pathutils.Contains(path, "installation_mode") {
		return true
	}

	// Block Firefox forced extension installs via Extensions\Install and Extensions\Locked
	if IsFirefoxExtensionsInstall(path) || IsFirefoxExtensionsLocked(path) {
		return true
	}

	return false
}

// ParseForcelistValues parses all values from a forcelist and returns extension IDs
func ParseForcelistValues(values map[string]string) []string {
	var extensionIDs []string

	for _, valueData := range values {
		extID := ExtractExtensionIDFromValue(valueData)
		if extID != "" {
			extensionIDs = append(extensionIDs, extID)
		}
	}

	return extensionIDs
}

// GetBrowserFromPath determines which browser a path belongs to
func GetBrowserFromPath(path string) string {
	pathLower := strings.ToLower(path)

	if strings.Contains(pathLower, "google\\chrome") || strings.Contains(pathLower, "chrome\\") {
		return "Chrome"
	}
	if strings.Contains(pathLower, "microsoft\\edge") || strings.Contains(pathLower, "edge\\") {
		return "Edge"
	}
	if strings.Contains(pathLower, "mozilla\\firefox") || strings.Contains(pathLower, "firefox\\") {
		return "Firefox"
	}

	return "Unknown"
}

// ValidateExtensionID checks if an extension ID has a valid format
func ValidateExtensionID(extID string) bool {
	if extID == "" {
		return false
	}

	// Chrome/Edge extension IDs are typically 32 lowercase letters (a-p)
	// Example: afdpoidmelmfapkoikmenejmcdpgecfe
	if len(extID) == 32 {
		for _, c := range extID {
			if c < 'a' || c > 'p' {
				return false
			}
		}
		return true
	}

	// Firefox extension IDs can be:
	// - {guid} format: {12345678-1234-1234-1234-123456789012}
	// - name@domain format: extension@developer.org
	if len(extID) > 0 {
		if extID[0] == '{' && extID[len(extID)-1] == '}' {
			return len(extID) >= 10 // Rough check for GUID format
		}
		if strings.Contains(extID, "@") {
			return len(extID) >= 5 // Rough check for name@domain format
		}
	}

	return false
}
