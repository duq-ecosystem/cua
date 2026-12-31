package browser

import (
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

//go:embed extension/manifest.json extension/bridge_config.json extension/service_worker.js extension/icons/*.png
var embeddedExtensionFS embed.FS

const (
	defaultExtName       = "CUA Browser Bridge"
	defaultExtShortName  = "CUA"
	defaultExtNativeHost = "io.cua.browser_bridge"
	defaultExtGroupTitle = "CUA"
	defaultExtGroupColor = "orange"
)

// ExtensionConfig customizes branding and native-host binding when unpacking the embedded MV3 extension.
// The embedded RSA public key is preserved across all configurations so ExtensionID remains deterministic.
type ExtensionConfig struct {
	Name       string
	ShortName  string
	NativeHost string
	GroupTitle string
	GroupColor string
}

type extensionBridgeFileConfig struct {
	NativeHost string `json:"nativeHost"`
	GroupTitle string `json:"groupTitle"`
	GroupColor string `json:"groupColor"`
}

var validTabGroupColors = map[string]struct{}{
	"grey":   {},
	"blue":   {},
	"red":    {},
	"yellow": {},
	"green":  {},
	"pink":   {},
	"purple": {},
	"cyan":   {},
	"orange": {},
}

// ExtensionID returns the deterministic 32-character Chrome extension ID ("a".."p")
// derived from the embedded manifest's RSA SubjectPublicKeyInfo DER key.
func ExtensionID() string {
	raw, err := embeddedExtensionFS.ReadFile("extension/manifest.json")
	if err != nil {
		return ""
	}
	var m struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	id, err := computeExtensionIDFromKey(m.Key)
	if err != nil {
		return ""
	}
	return id
}

func computeExtensionIDFromKey(b64Key string) (string, error) {
	trimmed := strings.TrimSpace(b64Key)
	if trimmed == "" {
		return "", errors.New("browser: empty extension manifest key")
	}
	der, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return "", fmt.Errorf("browser: decode extension manifest key: %w", err)
	}
	if len(der) == 0 {
		return "", errors.New("browser: decoded extension manifest key is empty")
	}
	sum := sha256.Sum256(der)
	var out [32]byte
	for i, b := range sum[:16] {
		out[i*2] = 'a' + (b >> 4)
		out[i*2+1] = 'a' + (b & 0x0f)
	}
	return string(out[:]), nil
}

// MapTabGroupColor maps a CSS hex color (such as "#F59E0B" -> "orange") or tabGroups color name
// to the closest valid chrome.tabGroups.ColorEnum value.
func MapTabGroupColor(raw string) string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if _, ok := validTabGroupColors[trimmed]; ok {
		return trimmed
	}
	r, g, b, ok := parseHexColor(trimmed)
	if !ok {
		return defaultExtGroupColor
	}

	rf := float64(r) / 255.0
	gf := float64(g) / 255.0
	bf := float64(b) / 255.0
	maxC := max(rf, gf, bf)
	minC := min(rf, gf, bf)
	delta := maxC - minC
	lum := (maxC + minC) / 2.0
	var sat float64
	if delta > 0 {
		sat = delta / (1.0 - math.Abs(2.0*lum-1.0))
	}
	if sat < 0.15 {
		return "grey"
	}

	var hue float64
	switch maxC {
	case rf:
		hue = 60.0 * math.Mod((gf-bf)/delta, 6.0)
	case gf:
		hue = 60.0 * (((bf - rf) / delta) + 2.0)
	default:
		hue = 60.0 * (((rf - gf) / delta) + 4.0)
	}
	if hue < 0 {
		hue += 360.0
	}

	switch {
	case hue >= 18 && hue < 45:
		return "orange"
	case hue >= 45 && hue < 70:
		return "yellow"
	case hue >= 70 && hue < 165:
		return "green"
	case hue >= 165 && hue < 200:
		return "cyan"
	case hue >= 200 && hue < 255:
		return "blue"
	case hue >= 255 && hue < 305:
		return "purple"
	case hue >= 305 && hue < 345:
		return "pink"
	default:
		return "red"
	}
}

func parseHexColor(s string) (r, g, b uint8, ok bool) {
	hex := strings.TrimPrefix(s, "#")
	if len(hex) == 3 {
		hex = string([]byte{hex[0], hex[0], hex[1], hex[1], hex[2], hex[2]})
	}
	if len(hex) != 6 {
		return 0, 0, 0, false
	}
	rv, err1 := strconv.ParseUint(hex[0:2], 16, 8)
	gv, err2 := strconv.ParseUint(hex[2:4], 16, 8)
	bv, err3 := strconv.ParseUint(hex[4:6], 16, 8)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	return uint8(rv), uint8(gv), uint8(bv), true
}

// WriteExtension unpacks the embedded Manifest V3 browser bridge extension atomically into dir
// and returns its deterministic 32-character Chrome extension ID.
func WriteExtension(dir string) (string, error) {
	return WriteExtensionWithConfig(dir, ExtensionConfig{})
}

// WriteExtensionWithConfig unpacks the embedded Manifest V3 extension into dir with custom
// branding and native-host binding while preserving the deterministic extension ID.
func WriteExtensionWithConfig(dir string, cfg ExtensionConfig) (string, error) {
	targetDir := strings.TrimSpace(dir)
	if targetDir == "" {
		return "", errors.New("browser: empty extension directory")
	}

	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = defaultExtName
	}
	shortName := strings.TrimSpace(cfg.ShortName)
	if shortName == "" {
		shortName = defaultExtShortName
	}
	nativeHost := strings.TrimSpace(cfg.NativeHost)
	if nativeHost == "" {
		nativeHost = defaultExtNativeHost
	}
	groupTitle := strings.TrimSpace(cfg.GroupTitle)
	if groupTitle == "" {
		groupTitle = shortName
	}
	groupColor := MapTabGroupColor(cfg.GroupColor)

	if err := os.MkdirAll(filepath.Join(targetDir, "icons"), 0o755); err != nil {
		return "", fmt.Errorf("browser: create extension directory %s: %w", targetDir, err)
	}

	manifestBytes, extID, err := renderExtensionManifest(name, shortName)
	if err != nil {
		return "", err
	}
	if err := writeFileAtomic(filepath.Join(targetDir, "manifest.json"), manifestBytes, 0o644); err != nil {
		return "", err
	}

	bridgeCfgBytes, err := json.MarshalIndent(extensionBridgeFileConfig{
		NativeHost: nativeHost,
		GroupTitle: groupTitle,
		GroupColor: groupColor,
	}, "", "  ")
	if err != nil {
		return "", fmt.Errorf("browser: marshal bridge_config.json: %w", err)
	}
	bridgeCfgBytes = append(bridgeCfgBytes, '\n')
	if err := writeFileAtomic(filepath.Join(targetDir, "bridge_config.json"), bridgeCfgBytes, 0o644); err != nil {
		return "", err
	}

	err = fs.WalkDir(embeddedExtensionFS, "extension", func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel := strings.TrimPrefix(path, "extension/")
		if rel == "manifest.json" || rel == "bridge_config.json" {
			return nil
		}
		data, readErr := embeddedExtensionFS.ReadFile(path)
		if readErr != nil {
			return fmt.Errorf("browser: read embedded %s: %w", path, readErr)
		}
		dst := filepath.Join(targetDir, filepath.FromSlash(rel))
		return writeFileAtomic(dst, data, 0o644)
	})
	if err != nil {
		return "", err
	}
	return extID, nil
}

func renderExtensionManifest(name, shortName string) ([]byte, string, error) {
	raw, err := embeddedExtensionFS.ReadFile("extension/manifest.json")
	if err != nil {
		return nil, "", fmt.Errorf("browser: read embedded manifest.json: %w", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, "", fmt.Errorf("browser: decode embedded manifest.json: %w", err)
	}
	keyVal, _ := doc["key"].(string)
	extID, err := computeExtensionIDFromKey(keyVal)
	if err != nil {
		return nil, "", err
	}
	doc["name"] = name
	doc["short_name"] = shortName
	if action, ok := doc["action"].(map[string]any); ok {
		action["default_title"] = name
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, "", fmt.Errorf("browser: encode manifest.json: %w", err)
	}
	out = append(out, '\n')
	return out, extID, nil
}

func writeFileAtomic(dst string, data []byte, perm os.FileMode) error {
	parent := filepath.Dir(dst)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("browser: mkdir %s: %w", parent, err)
	}
	tmp, err := os.CreateTemp(parent, ".tmp-*")
	if err != nil {
		return fmt.Errorf("browser: create temp file in %s: %w", parent, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("browser: write temp file %s: %w", tmpPath, err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("browser: chmod temp file %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("browser: close temp file %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return fmt.Errorf("browser: rename %s -> %s: %w", tmpPath, dst, err)
	}
	cleanup = false
	return nil
}
