// Package config manages application configuration, schema validation, and atomic persistence.
package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"sheep-get/internal/protocol"
	"slices"
	"strings"
)

// GenerateRandomToken generates a 32-character (16-byte) random hex token for APIKey.
func GenerateRandomToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("sheepget_%d", protocol.PortDefaultServer)
	}
	return hex.EncodeToString(b)
}

// ThemeMode specifies the UI theme mode.
type ThemeMode string

const (
	ThemeSystem ThemeMode = "system"
	ThemeLight  ThemeMode = "light"
	ThemeDark   ThemeMode = "dark"
)

// DuplicateURLPolicy specifies how duplicate URLs should be handled.
type DuplicateURLPolicy string

const (
	DuplicatePolicyPrompt            DuplicateURLPolicy = "prompt"
	DuplicatePolicySkipShowCompleted DuplicateURLPolicy = "skip_show_completed"
	DuplicatePolicyContinueOverwrite DuplicateURLPolicy = "continue_overwrite"
	DuplicatePolicyNumberedCopy      DuplicateURLPolicy = "numbered_copy"

	// Aliases maintained for backwards compatibility
	DuplicatePolicyAsk             DuplicateURLPolicy = DuplicatePolicyPrompt
	DuplicatePolicySkipShowDone    DuplicateURLPolicy = DuplicatePolicySkipShowCompleted
	DuplicatePolicyOverwrite       DuplicateURLPolicy = DuplicatePolicyContinueOverwrite
	DuplicatePolicySkipShowLegacy  DuplicateURLPolicy = "skip_show_done"
	DuplicatePolicyOverwriteLegacy DuplicateURLPolicy = "overwrite"
)

const (
	DefaultAccentColor = "#10b981" // Emerald-500

	// DefaultConnectionsPerTask is the single source of truth for the number of
	// HTTP chunk connections a download task uses when the user has not set a
	// per-task override. worker count == chunk count == connection count, so this
	// one value feeds every layer; no other package should redefine it.
	DefaultConnectionsPerTask = 32

	// DefaultMaxConcurrentDownloads is the default maximum number of tasks running concurrently.
	DefaultMaxConcurrentDownloads = 32
)

var hexColorRegex = regexp.MustCompile(`^#([A-Fa-f0-9]{6}|[A-Fa-f0-9]{3})$`)

// AppearanceConfig specifies UI appearance settings.
type AppearanceConfig struct {
	Theme       ThemeMode `json:"theme"`
	AccentColor string    `json:"accentColor"`
}

// CategoryConfig specifies an automatic archiving category rule.
type CategoryConfig struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Directory  string   `json:"directory"`
	Extensions []string `json:"extensions"`
	IsBuiltin  bool     `json:"isBuiltin"`
}

// DownloadConfig specifies download engine and directory rules.
type DownloadConfig struct {
	DuplicateURLPolicy        DuplicateURLPolicy `json:"duplicateUrlPolicy"`
	PreDownload               bool               `json:"preDownload"`
	SkipFileInfoConfirm       bool               `json:"skipFileInfoConfirm"`
	MaxConcurrentDownloads    int                `json:"maxConcurrentDownloads"`
	DefaultConnectionsPerTask int                `json:"defaultConnectionsPerTask"`
	SpeedLimitKB              int                `json:"speedLimitKB"`
	DefaultDirectory          string             `json:"defaultDirectory"`
	TempDirectory             string             `json:"tempDirectory"`
	UseServerFileTime         bool               `json:"useServerFileTime"`
	ShowProgressWindow        bool               `json:"showProgressWindow"`
	KeepCompletedInfo         bool               `json:"keepCompletedInfo"`
	// FocusProgressWindowOnComplete 决定下载完成时是否把进度窗口强制置前一次。关闭即静默下载：
	// 完成时既不呼出窗口，也不把正在看的窗口抢到前台。
	FocusProgressWindowOnComplete bool             `json:"focusProgressWindowOnComplete"`
	AutoRemoveCompletedOnOpen     bool             `json:"autoRemoveCompletedOnOpen"`
	BuiltinCategories             []CategoryConfig `json:"builtinCategories"`
	CustomCategories              []CategoryConfig `json:"customCategories"`
}

// UnmarshalJSON customizes unmarshaling to ensure showProgressWindow, keepCompletedInfo and
// focusProgressWindowOnComplete default to true when omitted.
func (d *DownloadConfig) UnmarshalJSON(data []byte) error {
	type alias DownloadConfig
	aux := &struct {
		ShowProgressWindow            *bool `json:"showProgressWindow"`
		KeepCompletedInfo             *bool `json:"keepCompletedInfo"`
		FocusProgressWindowOnComplete *bool `json:"focusProgressWindowOnComplete"`
		*alias
	}{
		alias: (*alias)(d),
	}
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}
	if aux.ShowProgressWindow == nil {
		d.ShowProgressWindow = true
	} else {
		d.ShowProgressWindow = *aux.ShowProgressWindow
	}
	if aux.KeepCompletedInfo == nil {
		d.KeepCompletedInfo = true
	} else {
		d.KeepCompletedInfo = *aux.KeepCompletedInfo
	}
	if aux.FocusProgressWindowOnComplete == nil {
		d.FocusProgressWindowOnComplete = true
	} else {
		d.FocusProgressWindowOnComplete = *aux.FocusProgressWindowOnComplete
	}
	return nil
}

// GeneralConfig specifies general application settings like autostart and server port.
type GeneralConfig struct {
	LaunchAtStartup bool `json:"launchAtStartup"`
	SilentStartup   bool `json:"silentStartup"`
	LightweightMode bool `json:"lightweightMode"`
	// EnableLogging 控制是否把运行日志写进数据目录的 logs/。默认关闭：正常使用不落盘，
	// 需要排查时才打开（滚动上限见 internal/logging）。
	EnableLogging        bool   `json:"enableLogging"`
	CheckUpdateOnStartup bool   `json:"checkUpdateOnStartup"`
	ServerPort           int    `json:"serverPort"`
	APIKey               string `json:"apiKey"`
}

// UnmarshalJSON customizes unmarshaling to ensure checkUpdateOnStartup defaults to true when omitted.
func (g *GeneralConfig) UnmarshalJSON(data []byte) error {
	type alias GeneralConfig
	aux := &struct {
		CheckUpdateOnStartup *bool `json:"checkUpdateOnStartup"`
		*alias
	}{
		alias: (*alias)(g),
	}
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}
	if aux.CheckUpdateOnStartup == nil {
		g.CheckUpdateOnStartup = true
	} else {
		g.CheckUpdateOnStartup = *aux.CheckUpdateOnStartup
	}
	return nil
}

// ProxyMode specifies the proxy strategy.
type ProxyMode string

const (
	ProxyModeDirect ProxyMode = "direct"
	ProxyModeSystem ProxyMode = "system"
	ProxyModeCustom ProxyMode = "custom"
)

// ProxyConfig specifies application network proxy settings.
type ProxyConfig struct {
	Mode        ProxyMode `json:"mode"`
	CustomAddr  string    `json:"customAddr"`
	CustomAddrs []string  `json:"customAddrs"`
}

// EffectiveCustomAddrs returns the ordered list of custom proxy addresses.
// When CustomAddrs is empty, it falls back to a non-empty CustomAddr for legacy compatibility.
func (p ProxyConfig) EffectiveCustomAddrs() []string {
	if len(p.CustomAddrs) > 0 {
		return append([]string(nil), p.CustomAddrs...)
	}
	if trimmed := strings.TrimSpace(p.CustomAddr); trimmed != "" {
		return []string{trimmed}
	}
	return nil
}

// proxySchemes lists the protocols the transport layer can apply as a custom proxy.
var proxySchemes = map[string]bool{"http": true, "https": true, "socks5": true}

// isValidProxyAddr reports whether addr can be applied as a custom proxy: an
// absolute URL with a supported scheme and a host.
func isValidProxyAddr(addr string) bool {
	parsed, err := url.Parse(addr)
	if err != nil || parsed.Host == "" {
		return false
	}
	return proxySchemes[strings.ToLower(parsed.Scheme)]
}

// normalizeProxyAddrs trims, validates, and deduplicates proxy addresses while preserving order.
func normalizeProxyAddrs(addrs []string) []string {
	seen := make(map[string]bool, len(addrs))
	valid := make([]string, 0, len(addrs))
	for _, raw := range addrs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || !isValidProxyAddr(trimmed) {
			continue
		}
		key := strings.ToLower(trimmed)
		if seen[key] {
			continue
		}
		seen[key] = true
		valid = append(valid, trimmed)
	}
	return valid
}

// TakeoverConfig specifies automatic browser takeover rules such as excluded sites and shortcuts.
type TakeoverConfig struct {
	ExcludedSites []string `json:"excludedSites"`
	PauseShortcut string   `json:"pauseShortcut"`
	ForceShortcut string   `json:"forceShortcut"`
}

// ClipboardConfig specifies clipboard monitoring settings.
type ClipboardConfig struct {
	Enabled bool `json:"enabled"`
}

// Settings represents the root settings structure.
type Settings struct {
	General    GeneralConfig    `json:"general"`
	Appearance AppearanceConfig `json:"appearance"`
	Download   DownloadConfig   `json:"download"`
	Proxy      ProxyConfig      `json:"proxy"`
	Takeover   TakeoverConfig   `json:"takeover"`
	Clipboard  ClipboardConfig  `json:"clipboard"`
}

func cloneCategories(cats []CategoryConfig) []CategoryConfig {
	if cats == nil {
		return nil
	}
	out := make([]CategoryConfig, len(cats))
	for i, c := range cats {
		c.Extensions = slices.Clone(c.Extensions)
		out[i] = c
	}
	return out
}

// Clone 深拷贝设置及其全部切片，确保调用方改写分类、代理或排除站点不会污染缓存快照或产生数据竞争。
func (s Settings) Clone() Settings {
	cp := s
	cp.Download.BuiltinCategories = cloneCategories(s.Download.BuiltinCategories)
	cp.Download.CustomCategories = cloneCategories(s.Download.CustomCategories)
	cp.Proxy.CustomAddrs = slices.Clone(s.Proxy.CustomAddrs)
	cp.Takeover.ExcludedSites = slices.Clone(s.Takeover.ExcludedSites)
	return cp
}

// DefaultBuiltinCategories returns the 6 preset built-in categories with their relative subdirectories and extensions.
// 遵循零侵扰原则：默认接管分组中剔除所有浏览器原生可直接打开预览的常见格式（如 mp4, webm, mp3, png, jpg, gif, webp, svg, ico, bmp, txt）。
// 浏览器内嵌媒体播放由专用悬浮条/嗅探器覆盖，日常浏览看图与视频预览绝不受下载弹窗打断。
func DefaultBuiltinCategories(defaultDownloadDir string) []CategoryConfig {
	return []CategoryConfig{
		{
			ID:         "builtin-video",
			Name:       "视频",
			Directory:  "Videos",
			Extensions: []string{"mkv", "avi", "mov", "wmv", "flv", "m4v", "ts", "m3u8", "rmvb"},
			IsBuiltin:  true,
		},
		{
			ID:         "builtin-audio",
			Name:       "音频",
			Directory:  "Audio",
			Extensions: []string{"flac", "ape", "wav", "aac", "ogg", "m4a", "wma", "opus"},
			IsBuiltin:  true,
		},
		{
			ID:         "builtin-image",
			Name:       "图片",
			Directory:  "Images",
			Extensions: []string{"psd", "ai", "raw", "cr2", "nef", "dng", "tiff", "eps", "cdr"},
			IsBuiltin:  true,
		},
		{
			ID:         "builtin-archive",
			Name:       "压缩包",
			Directory:  "Archives",
			Extensions: []string{"zip", "rar", "7z", "tar", "gz", "bz2", "xz", "tgz", "iso"},
			IsBuiltin:  true,
		},
		{
			ID:         "builtin-software",
			Name:       "软件",
			Directory:  "Software",
			Extensions: []string{"exe", "msi", "dmg", "pkg", "deb", "rpm", "apk", "appimage", "iso"},
			IsBuiltin:  true,
		},
		{
			ID:         "builtin-file",
			Name:       "文件",
			Directory:  "Files",
			Extensions: []string{"doc", "docx", "pdf", "xls", "xlsx", "ppt", "pptx", "epub", "bin"},
			IsBuiltin:  true,
		},
	}
}

// NormalizeCategorySubdirectory converts an absolute or relative directory into a clean relative
// subdirectory path anchored under defaultDir. Returns "" if it targets defaultDir itself.
func NormalizeCategorySubdirectory(dir, defaultDir string) string {
	clean := strings.TrimSpace(dir)
	if clean == "" || clean == "." {
		return ""
	}
	if defaultDir != "" && filepath.IsAbs(clean) {
		rel, err := filepath.Rel(defaultDir, clean)
		if err == nil && !strings.HasPrefix(rel, "..") && rel != "." {
			return rel
		}
		if err == nil && rel == "." {
			return ""
		}
	}
	if !filepath.IsAbs(clean) {
		return filepath.Clean(clean)
	}
	return clean
}

// NormalizeExtensions trims, lowercases, removes leading dots and eliminates duplicates.
func NormalizeExtensions(exts []string) []string {
	seen := make(map[string]bool)
	var result []string
	for _, ext := range exts {
		clean := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(ext, ".")))
		if clean != "" && !seen[clean] {
			seen[clean] = true
			result = append(result, clean)
		}
	}
	return result
}

// NormalizeSite cleans a domain/hostname pattern, stripping scheme, port, and trailing paths while preserving wildcards.
func NormalizeSite(site string) string {
	site = strings.TrimSpace(strings.ToLower(site))
	if site == "" {
		return ""
	}
	if strings.Contains(site, "://") {
		if u, err := url.Parse(site); err == nil && u.Host != "" {
			site = u.Host
		}
	}
	if host, _, err := net.SplitHostPort(site); err == nil {
		site = host
	}
	site = strings.Trim(site, "/")
	if idx := strings.Index(site, "/"); idx != -1 {
		site = site[:idx]
	}
	site = strings.TrimPrefix(site, ".")
	return site
}

// NormalizeSites deduplicates and normalizes a list of sites.
func NormalizeSites(sites []string) []string {
	if len(sites) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(sites))
	result := make([]string, 0, len(sites))
	for _, s := range sites {
		norm := NormalizeSite(s)
		if norm == "" {
			continue
		}
		if _, exists := seen[norm]; !exists {
			seen[norm] = struct{}{}
			result = append(result, norm)
		}
	}
	return result
}

// SiteMatchesExcluded checks if a page host matches an excluded site pattern.
// Supports:
// 1. Exact match and subdomains: "github.com" matches "github.com" and "*.github.com".
// 2. Wildcard prefix: "*.github.com" matches "github.com", "api.github.com", "sub.api.github.com".
// 3. General glob wildcard patterns: e.g. "*cdn*", "*.org", "dl-*.site.com".
func SiteMatchesExcluded(pageSite string, excludedSites []string) bool {
	normPage := NormalizeSite(pageSite)
	if normPage == "" {
		return false
	}
	for _, excluded := range excludedSites {
		pattern := NormalizeSite(excluded)
		if pattern == "" {
			continue
		}
		// Exact domain match
		if normPage == pattern {
			return true
		}
		// Pattern starts with "*." like "*.github.com"
		if strings.HasPrefix(pattern, "*.") {
			root := strings.TrimPrefix(pattern, "*.")
			if normPage == root || strings.HasSuffix(normPage, "."+root) {
				return true
			}
		}
		// Plain domain pattern "github.com" matches subdomains "api.github.com"
		if !strings.Contains(pattern, "*") {
			if strings.HasSuffix(normPage, "."+pattern) {
				return true
			}
		}
		// General wildcard matching via path.Match
		if strings.Contains(pattern, "*") {
			if matched, _ := path.Match(pattern, normPage); matched {
				return true
			}
		}
	}
	return false
}

// DefaultSettings returns valid default settings with provided default download and temp directories.
func DefaultSettings(defaultDownloadDir, defaultTempDir string) Settings {
	builtinCategories := DefaultBuiltinCategories(defaultDownloadDir)
	return Settings{
		General: GeneralConfig{
			LaunchAtStartup:      false,
			SilentStartup:        false,
			LightweightMode:      false,
			EnableLogging:        false,
			CheckUpdateOnStartup: true,
			ServerPort:           protocol.PortDefaultServer,
		},
		Appearance: AppearanceConfig{
			Theme:       ThemeSystem,
			AccentColor: DefaultAccentColor,
		},
		Download: DownloadConfig{
			DuplicateURLPolicy:            DuplicatePolicyAsk,
			PreDownload:                   false,
			SkipFileInfoConfirm:           false,
			MaxConcurrentDownloads:        DefaultMaxConcurrentDownloads,
			DefaultConnectionsPerTask:     DefaultConnectionsPerTask,
			SpeedLimitKB:                  0,
			DefaultDirectory:              defaultDownloadDir,
			TempDirectory:                 defaultTempDir,
			UseServerFileTime:             false,
			ShowProgressWindow:            true,
			KeepCompletedInfo:             true,
			FocusProgressWindowOnComplete: true,
			AutoRemoveCompletedOnOpen:     false,
			BuiltinCategories:             builtinCategories,
			CustomCategories:              []CategoryConfig{},
		},
		Proxy: ProxyConfig{
			Mode:        ProxyModeSystem,
			CustomAddr:  "",
			CustomAddrs: []string{},
		},
		Takeover: TakeoverConfig{
			ExcludedSites: []string{},
			PauseShortcut: "Delete",
			ForceShortcut: "Insert",
		},
		Clipboard: ClipboardConfig{
			Enabled: false,
		},
	}
}

// ValidateAndFallback validates configuration fields and safely falls back to defaults for invalid/empty values.
func (s Settings) ValidateAndFallback(fallbackDownloadDir, fallbackTempDir string) Settings {
	defaults := DefaultSettings(fallbackDownloadDir, fallbackTempDir)

	// Validate ServerPort
	if s.General.ServerPort < 1024 || s.General.ServerPort > 65535 {
		s.General.ServerPort = protocol.PortDefaultServer
	}
	s.General.APIKey = strings.TrimSpace(s.General.APIKey)
	if s.General.APIKey == "" {
		s.General.APIKey = GenerateRandomToken()
	}
	// Validate Theme
	switch s.Appearance.Theme {
	case ThemeSystem, ThemeLight, ThemeDark:
	default:
		s.Appearance.Theme = defaults.Appearance.Theme
	}

	// Validate AccentColor
	s.Appearance.AccentColor = strings.TrimSpace(s.Appearance.AccentColor)
	if !hexColorRegex.MatchString(s.Appearance.AccentColor) {
		s.Appearance.AccentColor = defaults.Appearance.AccentColor
	}

	// Validate DuplicateURLPolicy
	switch s.Download.DuplicateURLPolicy {
	case DuplicatePolicyPrompt, DuplicatePolicySkipShowDone, DuplicatePolicyOverwrite, DuplicatePolicyNumberedCopy:
	case "ask":
		s.Download.DuplicateURLPolicy = DuplicatePolicyPrompt
	case "skip_show_done":
		s.Download.DuplicateURLPolicy = DuplicatePolicySkipShowDone
	case "overwrite":
		s.Download.DuplicateURLPolicy = DuplicatePolicyOverwrite
	default:
		s.Download.DuplicateURLPolicy = defaults.Download.DuplicateURLPolicy
	}

	// Interlocking: SkipFileInfoConfirm requires PreDownload
	if !s.Download.PreDownload {
		s.Download.SkipFileInfoConfirm = false
	}

	// Validate MaxConcurrentDownloads (bounded 1-32)
	if s.Download.MaxConcurrentDownloads < 1 || s.Download.MaxConcurrentDownloads > 32 {
		s.Download.MaxConcurrentDownloads = defaults.Download.MaxConcurrentDownloads
	}

	// Validate DefaultConnectionsPerTask (bounded 1-32)
	if s.Download.DefaultConnectionsPerTask < 1 || s.Download.DefaultConnectionsPerTask > 32 {
		s.Download.DefaultConnectionsPerTask = defaults.Download.DefaultConnectionsPerTask
	}

	// Validate SpeedLimitKB (>= 0)
	if s.Download.SpeedLimitKB < 0 {
		s.Download.SpeedLimitKB = 0
	}

	// Validate DefaultDirectory
	s.Download.DefaultDirectory = strings.TrimSpace(s.Download.DefaultDirectory)
	if s.Download.DefaultDirectory == "" {
		s.Download.DefaultDirectory = defaults.Download.DefaultDirectory
	}

	// Validate TempDirectory
	s.Download.TempDirectory = strings.TrimSpace(s.Download.TempDirectory)
	if s.Download.TempDirectory == "" {
		s.Download.TempDirectory = defaults.Download.TempDirectory
	}

	// Validate BuiltinCategories
	defaultBuiltins := DefaultBuiltinCategories(s.Download.DefaultDirectory)
	if len(s.Download.BuiltinCategories) == 0 {
		s.Download.BuiltinCategories = defaultBuiltins
	} else {
		existingMap := make(map[string]CategoryConfig)
		for _, cat := range s.Download.BuiltinCategories {
			if cat.ID != "" {
				existingMap[cat.ID] = cat
			} else if cat.Name != "" {
				existingMap[cat.Name] = cat
			}
		}

		var merged []CategoryConfig
		for _, defCat := range defaultBuiltins {
			existing, ok := existingMap[defCat.ID]
			if !ok {
				existing, ok = existingMap[defCat.Name]
			}
			if ok {
				dir := strings.TrimSpace(existing.Directory)
				var exts []string
				if existing.Extensions != nil {
					exts = NormalizeExtensions(existing.Extensions)
				} else {
					exts = defCat.Extensions
				}
				normalizedDir := NormalizeCategorySubdirectory(dir, s.Download.DefaultDirectory)
				// If old config stored absolute path matching built-in suffix, restore relative name
				if filepath.IsAbs(normalizedDir) && strings.EqualFold(filepath.Base(normalizedDir), defCat.Directory) {
					normalizedDir = defCat.Directory
				}
				merged = append(merged, CategoryConfig{
					ID:         defCat.ID,
					Name:       defCat.Name,
					Directory:  normalizedDir,
					Extensions: exts,
					IsBuiltin:  true,
				})
			} else {
				merged = append(merged, defCat)
			}
		}
		s.Download.BuiltinCategories = merged
	}

	// Validate CustomCategories
	if s.Download.CustomCategories == nil {
		s.Download.CustomCategories = []CategoryConfig{}
	} else {
		var validCustom []CategoryConfig
		for i, cat := range s.Download.CustomCategories {
			name := strings.TrimSpace(cat.Name)
			if name == "" {
				continue
			}
			id := cat.ID
			if id == "" {
				id = fmt.Sprintf("custom-%d", i+1)
			}
			dir := strings.TrimSpace(cat.Directory)
			if dir == "" {
				dir = s.Download.DefaultDirectory
			}
			validCustom = append(validCustom, CategoryConfig{
				ID:         id,
				Name:       name,
				Directory:  dir,
				Extensions: NormalizeExtensions(cat.Extensions),
				IsBuiltin:  false,
			})
		}
		s.Download.CustomCategories = validCustom
	}
	// Validate Proxy
	switch s.Proxy.Mode {
	case ProxyModeDirect, ProxyModeSystem, ProxyModeCustom:
	default:
		s.Proxy.Mode = defaults.Proxy.Mode
	}
	rawAddrs := s.Proxy.CustomAddrs
	if len(rawAddrs) == 0 && strings.TrimSpace(s.Proxy.CustomAddr) != "" {
		rawAddrs = []string{s.Proxy.CustomAddr}
	}
	validAddrs := normalizeProxyAddrs(rawAddrs)
	s.Proxy.CustomAddrs = validAddrs
	if len(validAddrs) > 0 {
		s.Proxy.CustomAddr = validAddrs[0]
	} else {
		s.Proxy.CustomAddr = ""
	}
	// 自定义地址是传输层构造代理的唯一输入，必须是可解析的受支持协议 URL。
	// 若处于自定义代理模式但没有任何合法地址，整组回退默认代理，避免留下"显示已启用、实际直连"的配置。
	if s.Proxy.Mode == ProxyModeCustom && len(s.Proxy.CustomAddrs) == 0 {
		s.Proxy = defaults.Proxy
	}
	// Validate Takeover
	if s.Takeover.ExcludedSites == nil {
		s.Takeover.ExcludedSites = []string{}
	} else {
		s.Takeover.ExcludedSites = NormalizeSites(s.Takeover.ExcludedSites)
	}
	s.Takeover.PauseShortcut = strings.TrimSpace(s.Takeover.PauseShortcut)
	if s.Takeover.PauseShortcut == "" {
		s.Takeover.PauseShortcut = defaults.Takeover.PauseShortcut
	}
	s.Takeover.ForceShortcut = strings.TrimSpace(s.Takeover.ForceShortcut)
	if s.Takeover.ForceShortcut == "" {
		s.Takeover.ForceShortcut = defaults.Takeover.ForceShortcut
	}

	// Validate Clipboard
	// Boolean fields are retained as-is

	return s
}

// AllExtensions returns the union of the extensions across all categories
// (both builtin and custom), normalized and de-duplicated.
func (d DownloadConfig) AllExtensions() []string {
	var exts []string
	for _, cat := range d.BuiltinCategories {
		exts = append(exts, cat.Extensions...)
	}
	for _, cat := range d.CustomCategories {
		exts = append(exts, cat.Extensions...)
	}
	return NormalizeExtensions(exts)
}

// ResolveCategory returns the matched CategoryConfig and whether a matching rule was found.
// Precedence:
// 1. First matching custom category in CustomCategories (top-to-bottom order).
// 2. Matching non-file built-in category (video, audio, image, archive, software).
// 3. Explicit extension match in built-in "文件" category.
// 4. Common media semantic fallback (mp4, webm -> 视频; mp3 -> 音频; png, jpg, gif, webp, svg 等 -> 图片).
// 5. Unmatched fallback into built-in "文件" category (or DefaultDirectory).
func (d DownloadConfig) ResolveCategory(filename string) (CategoryConfig, bool) {
	ext := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(filepath.Ext(filename), ".")))

	buildResult := func(cat CategoryConfig) (CategoryConfig, bool) {
		return CategoryConfig{
			ID:         cat.ID,
			Name:       cat.Name,
			Directory:  cat.Directory,
			Extensions: cat.Extensions,
			IsBuiltin:  cat.IsBuiltin,
		}, true
	}

	if ext != "" {
		// 1. Custom categories (first match wins)
		for _, cat := range d.CustomCategories {
			for _, catExt := range cat.Extensions {
				if strings.EqualFold(strings.TrimPrefix(catExt, "."), ext) {
					return buildResult(cat)
				}
			}
		}

		// 2. Built-in non-file categories
		var fileCat *CategoryConfig
		for i := range d.BuiltinCategories {
			cat := &d.BuiltinCategories[i]
			if cat.ID == "builtin-file" || cat.Name == "文件" {
				fileCat = cat
				continue
			}
			for _, catExt := range cat.Extensions {
				if strings.EqualFold(strings.TrimPrefix(catExt, "."), ext) {
					return buildResult(*cat)
				}
			}
		}

		// 3. Check explicit file category extensions
		if fileCat != nil {
			for _, catExt := range fileCat.Extensions {
				if strings.EqualFold(strings.TrimPrefix(catExt, "."), ext) {
					return buildResult(*fileCat)
				}
			}
		}

		// 4. Common media semantic fallback: 为避免接管打断浏览器在线预览，内置默认接管清单中移除了
		// mp4/png/jpg 等常见格式，但在任务归档落盘时仍智能归入对应内置媒体分类，避免无端落入“文件”。
		if cat, ok := d.resolveCommonMediaFallback(ext); ok {
			return buildResult(cat)
		}
	}

	// 5. Fallback: unmatched files enter "文件" category
	for i := range d.BuiltinCategories {
		cat := &d.BuiltinCategories[i]
		if cat.ID == "builtin-file" || cat.Name == "文件" {
			return buildResult(*cat)
		}
	}

	return CategoryConfig{
		ID:        "builtin-file",
		Name:      "文件",
		Directory: d.DefaultDirectory,
		IsBuiltin: true,
	}, false
}

var (
	commonVideoSemanticExts = map[string]bool{
		"mp4": true, "webm": true,
	}
	commonAudioSemanticExts = map[string]bool{
		"mp3": true,
	}
	commonImageSemanticExts = map[string]bool{
		"jpg": true, "jpeg": true, "png": true, "gif": true, "webp": true, "svg": true, "bmp": true, "ico": true,
	}
)

func (d DownloadConfig) resolveCommonMediaFallback(ext string) (CategoryConfig, bool) {
	var targetID string
	if commonVideoSemanticExts[ext] {
		targetID = "builtin-video"
	} else if commonAudioSemanticExts[ext] {
		targetID = "builtin-audio"
	} else if commonImageSemanticExts[ext] {
		targetID = "builtin-image"
	}
	if targetID == "" {
		return CategoryConfig{}, false
	}
	for _, cat := range d.BuiltinCategories {
		if cat.ID == targetID {
			return cat, true
		}
	}
	return CategoryConfig{}, false
}

// ResolveDestination returns the matched category and its dynamic save directory for a filename
// in one step. 统一根据当前 DefaultDirectory 动态拼装相对子目录，保证前缀变动时所有分类实时联动。
func (d DownloadConfig) ResolveDestination(filename string) (CategoryConfig, string) {
	cat, _ := d.ResolveCategory(filename)
	return cat, d.destinationDirectory(cat)
}

// ResolveCategoryDestination returns an explicitly chosen category and its save directory.
// categoryID 为空或不在当前配置里时退回按文件名命中分类，与 ResolveDestination 同一条规则。
// 界面切换分类时用它取落点：相对子目录的拼装只在 destinationDirectory 一处发生。
func (d DownloadConfig) ResolveCategoryDestination(categoryID, filename string) (CategoryConfig, string) {
	if cat, ok := d.categoryByID(categoryID); ok {
		return cat, d.destinationDirectory(cat)
	}
	return d.ResolveDestination(filename)
}

// categoryByID 先查自定义分类（用户排序即优先级），再查内置分类。
func (d DownloadConfig) categoryByID(id string) (CategoryConfig, bool) {
	if id == "" {
		return CategoryConfig{}, false
	}
	for _, cat := range d.CustomCategories {
		if cat.ID == id {
			return cat, true
		}
	}
	for _, cat := range d.BuiltinCategories {
		if cat.ID == id {
			return cat, true
		}
	}
	return CategoryConfig{}, false
}

// destinationDirectory 是“分类目录 + 默认目录”的唯一拼装规则。
func (d DownloadConfig) destinationDirectory(cat CategoryConfig) string {
	subDir := strings.TrimSpace(cat.Directory)
	switch {
	case subDir == "" || subDir == ".":
		return d.DefaultDirectory
	case filepath.IsAbs(subDir):
		return subDir
	default:
		return filepath.Join(d.DefaultDirectory, subDir)
	}
}

// ResolveCategoryDirectory returns the save directory for a given filename.
func (d DownloadConfig) ResolveCategoryDirectory(filename string) string {
	_, dir := d.ResolveDestination(filename)
	return dir
}

// AssignExtensionToCategory assigns an extension to the target category by ID.
// Returns the updated DownloadConfig and whether any changes were made.
// Rules:
//  1. If extension is empty or target category does not exist: no-op.
//  2. If extension is already in target category: no-op.
//  3. If target is a custom category: remove extension from all other custom categories,
//     and preserve in builtin categories (overlapping rules).
//  4. If target is a builtin category: remove extension from all custom categories AND
//     all other builtin categories.
func (d DownloadConfig) AssignExtensionToCategory(ext, targetCategoryID string) (DownloadConfig, bool) {
	cleanExt := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(ext, ".")))
	if cleanExt == "" || targetCategoryID == "" {
		return d, false
	}

	targetIsCustom := false
	targetIsBuiltin := false
	for _, c := range d.CustomCategories {
		if c.ID == targetCategoryID {
			targetIsCustom = true
			break
		}
	}
	if !targetIsCustom {
		for _, c := range d.BuiltinCategories {
			if c.ID == targetCategoryID {
				targetIsBuiltin = true
				break
			}
		}
	}
	if !targetIsCustom && !targetIsBuiltin {
		return d, false
	}

	removeExt := func(exts []string) ([]string, bool) {
		var filtered []string
		removed := false
		for _, e := range exts {
			if strings.EqualFold(strings.TrimPrefix(e, "."), cleanExt) {
				removed = true
			} else {
				filtered = append(filtered, e)
			}
		}
		return filtered, removed
	}

	changed := false

	// Check if already in target
	targetHasExt := false
	if targetIsCustom {
		for _, c := range d.CustomCategories {
			if c.ID == targetCategoryID {
				for _, e := range c.Extensions {
					if strings.EqualFold(strings.TrimPrefix(e, "."), cleanExt) {
						targetHasExt = true
						break
					}
				}
			}
		}
	} else {
		for _, c := range d.BuiltinCategories {
			if c.ID == targetCategoryID {
				for _, e := range c.Extensions {
					if strings.EqualFold(strings.TrimPrefix(e, "."), cleanExt) {
						targetHasExt = true
						break
					}
				}
			}
		}
	}

	// 1. Remove from all conflicting custom categories
	// (If target is custom: remove from other custom categories; if target is builtin: remove from ALL custom categories)
	newCustom := make([]CategoryConfig, len(d.CustomCategories))
	for i, c := range d.CustomCategories {
		if targetIsCustom && c.ID == targetCategoryID {
			newCustom[i] = c
		} else {
			filtered, rem := removeExt(c.Extensions)
			if rem {
				changed = true
			}
			c.Extensions = filtered
			newCustom[i] = c
		}
	}

	// 2. If target is builtin: remove from all other builtin categories.
	// If target is custom: keep builtin categories intact (overlapping rule).
	newBuiltin := make([]CategoryConfig, len(d.BuiltinCategories))
	for i, c := range d.BuiltinCategories {
		if targetIsBuiltin && c.ID != targetCategoryID {
			filtered, rem := removeExt(c.Extensions)
			if rem {
				changed = true
			}
			c.Extensions = filtered
			newBuiltin[i] = c
		} else {
			newBuiltin[i] = c
		}
	}

	// 3. Add to target category if not already present
	if !targetHasExt {
		if targetIsCustom {
			for i := range newCustom {
				if newCustom[i].ID == targetCategoryID {
					newCustom[i].Extensions = append(slices.Clone(newCustom[i].Extensions), cleanExt)
					changed = true
					break
				}
			}
		} else {
			for i := range newBuiltin {
				if newBuiltin[i].ID == targetCategoryID {
					newBuiltin[i].Extensions = append(slices.Clone(newBuiltin[i].Extensions), cleanExt)
					changed = true
					break
				}
			}
		}
	}

	d.CustomCategories = newCustom
	d.BuiltinCategories = newBuiltin
	return d, changed
}

// SetCategoryDirectory updates the save directory for a category (custom or builtin) by ID.
// It automatically normalizes absolute paths under DefaultDirectory to relative subdirectories.
func (d DownloadConfig) SetCategoryDirectory(targetCategoryID, dir string) (DownloadConfig, bool) {
	if targetCategoryID == "" {
		return d, false
	}
	normalized := NormalizeCategorySubdirectory(dir, d.DefaultDirectory)

	// 1. Try custom categories
	for i := range d.CustomCategories {
		if d.CustomCategories[i].ID == targetCategoryID {
			if d.CustomCategories[i].Directory != normalized {
				d.CustomCategories = cloneCategories(d.CustomCategories)
				d.CustomCategories[i].Directory = normalized
				return d, true
			}
			return d, false
		}
	}

	// 2. Try builtin categories
	for i := range d.BuiltinCategories {
		if d.BuiltinCategories[i].ID == targetCategoryID {
			if d.BuiltinCategories[i].Directory != normalized {
				d.BuiltinCategories = cloneCategories(d.BuiltinCategories)
				d.BuiltinCategories[i].Directory = normalized
				return d, true
			}
			return d, false
		}
	}

	return d, false
}

// ResetBuiltinCategoryExtensions restores one builtin category's takeover extensions to its
// preset list. 保存子目录和其他分类都属于用户配置，重置接管类型时保持不变。
// Returns the updated DownloadConfig and whether any changes were made.
func (d DownloadConfig) ResetBuiltinCategoryExtensions(targetCategoryID string) (DownloadConfig, bool) {
	preset, ok := builtinPresetExtensions(targetCategoryID)
	if !ok {
		return d, false
	}
	for i := range d.BuiltinCategories {
		if d.BuiltinCategories[i].ID != targetCategoryID {
			continue
		}
		if slices.Equal(NormalizeExtensions(d.BuiltinCategories[i].Extensions), preset) {
			return d, false
		}
		d.BuiltinCategories = cloneCategories(d.BuiltinCategories)
		d.BuiltinCategories[i].Extensions = slices.Clone(preset)
		return d, true
	}
	return d, false
}

// builtinPresetExtensions returns the preset takeover extensions for a builtin category ID.
func builtinPresetExtensions(id string) ([]string, bool) {
	if id == "" {
		return nil, false
	}
	for _, cat := range DefaultBuiltinCategories("") {
		if cat.ID == id {
			return cat.Extensions, true
		}
	}
	return nil, false
}
