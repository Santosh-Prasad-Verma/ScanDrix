// Copyright (c) 2026 ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// Domain: scandrix.dev

package configengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/domain"
)

// InRepoConfigParser parses and validates repository-embedded configuration files.
type InRepoConfigParser struct{}

// NewInRepoConfigParser constructs a parser for in-repo configuration.
func NewInRepoConfigParser() *InRepoConfigParser {
	return &InRepoConfigParser{}
}

// IsConfigFilePath checks whether a path matches known ScanDrix in-repo configuration paths.
func (p *InRepoConfigParser) IsConfigFilePath(filePath string) bool {
	clean := filepath.ToSlash(filepath.Clean(filePath))
	clean = strings.TrimPrefix(strings.TrimPrefix(clean, "./"), "/")
	base := filepath.Base(clean)

	if base == ".scandrix.yml" || base == ".scandrix.yaml" || base == ".scandrix.json" || base == ".scandrix.ts" ||
		base == ".drixy.yaml" || base == ".drixy.yml" ||
		base == ".coderabbit.yaml" || base == ".coderabbit.yml" || base == ".coderabbit.ts" {
		return true
	}
	if clean == ".scandrix/config.json" || clean == ".scandrix/config.yml" || clean == ".scandrix/config.yaml" || clean == ".scandrix/config.ts" ||
		strings.HasSuffix(clean, "/.scandrix/config.json") || strings.HasSuffix(clean, "/.scandrix/config.yml") ||
		strings.HasSuffix(clean, "/.scandrix/config.yaml") || strings.HasSuffix(clean, "/.scandrix/config.ts") {
		return true
	}
	if clean == ".drixy/config.json" || clean == ".drixy/config.yml" || clean == ".drixy/config.yaml" {
		return true
	}
	return false
}

// IsSubdirRulePath reports whether filePath belongs to a `.scandrix/rules/` directory and returns its scoping directory.
func (p *InRepoConfigParser) IsSubdirRulePath(filePath string) (string, bool) {
	clean := filepath.ToSlash(filepath.Clean(filePath))
	clean = strings.TrimPrefix(strings.TrimPrefix(clean, "./"), "/")
	ext := strings.ToLower(filepath.Ext(clean))
	if ext != ".md" && ext != ".mdx" && ext != ".yaml" && ext != ".yml" {
		return "", false
	}
	if strings.HasPrefix(clean, ".scandrix/rules/") {
		return ".", true
	}
	if idx := strings.Index(clean, "/.scandrix/rules/"); idx > 0 {
		return clean[:idx], true
	}
	return "", false
}

// SubdirScopeForConfigPath extracts the directory prefix for nested `.scandrix.*` or `.scandrix/config.*` files.
func (p *InRepoConfigParser) SubdirScopeForConfigPath(filePath string) string {
	clean := filepath.ToSlash(filepath.Clean(filePath))
	clean = strings.TrimPrefix(strings.TrimPrefix(clean, "./"), "/")
	if idx := strings.Index(clean, "/.scandrix/"); idx > 0 {
		return clean[:idx]
	}
	dir := filepath.ToSlash(filepath.Dir(clean))
	if dir == "" || dir == "." {
		return "."
	}
	return dir
}

var (
	tsForbiddenGadgetPattern = regexp.MustCompile(`(?i)\b(?:require|eval|Function|import\s*\(|process|globalThis|child_process|XMLHttpRequest|fetch\s*\(|fs\b|Bun\b|Deno\b)\b|\$\{`)
	tsCommentLinePattern     = regexp.MustCompile(`(?m)//[^\n]*$`)
	tsExportDefaultPattern   = regexp.MustCompile(`(?s)(?:export\s+default|module\.exports\s*=)\s*(\{[\s\S]*\})(?:\s*(?:as\s+const|satisfies\s+[A-Za-z0-9_<>.]+)\s*)?;?\s*$`)
	tsTrailingCommaPattern   = regexp.MustCompile(`,(\s*[}\]])`)
)

// EvaluateTSConfig parses `.scandrix/config.ts` using an isolated sandbox runner if supplied,
// or strictly validates and evaluates static exported object literals with zero host JS execution.
func (p *InRepoConfigParser) EvaluateTSConfig(
	ctx context.Context,
	filePath string,
	rawSource []byte,
	sandboxRunner TSConfigSandboxRunner,
) (*InRepoConfiguration, []string, error) {
	if len(rawSource) == 0 {
		return nil, nil, fmt.Errorf("TypeScript config %s is empty", filePath)
	}
	if len(rawSource) > 64*1024 {
		return nil, nil, fmt.Errorf("TypeScript config %s exceeds 64 KiB cap", filePath)
	}
	if tsForbiddenGadgetPattern.Match(rawSource) {
		return nil, nil, fmt.Errorf("TypeScript config %s contains disallowed runtime gadget or dynamic import", filePath)
	}

	if sandboxRunner != nil {
		jsonBytes, err := sandboxRunner.EvaluateTypeScriptConfig(ctx, filePath, rawSource)
		if err != nil {
			return nil, nil, fmt.Errorf("isolated TS config evaluation failed for %s: %w", filePath, err)
		}
		return p.ParseContent(".scandrix/config.json", jsonBytes)
	}

	cleaned := tsCommentLinePattern.ReplaceAllString(string(rawSource), "")
	matches := tsExportDefaultPattern.FindStringSubmatch(strings.TrimSpace(cleaned))
	if len(matches) < 2 {
		return nil, nil, fmt.Errorf("TypeScript config %s must export a static configuration object without dynamic runtime logic", filePath)
	}
	objLiteral := tsTrailingCommaPattern.ReplaceAllString(matches[1], "$1")
	return p.ParseContent(".scandrix/config.yaml", []byte(objLiteral))
}

// FetchRemoteConfig safely retrieves and parses an organization or central `remote_config` URL (HTTPS required, SSRF-checked).
func (p *InRepoConfigParser) FetchRemoteConfig(ctx context.Context, rawURL string, httpClient *http.Client) (*InRepoConfiguration, []string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, nil, fmt.Errorf("invalid remote_config URL: %w", err)
	}
	if u.User != nil || u.Host == "" {
		return nil, nil, errors.New("remote_config URL must specify a host without embedded credentials")
	}
	host := strings.ToLower(u.Hostname())
	ip := net.ParseIP(host)
	isLoopback := host == "localhost" || (ip != nil && ip.IsLoopback())
	if strings.EqualFold(u.Scheme, "http") {
		if !isLoopback {
			return nil, nil, fmt.Errorf("remote_config URL must use HTTPS (got %q)", rawURL)
		}
	} else if !strings.EqualFold(u.Scheme, "https") {
		return nil, nil, fmt.Errorf("unsupported remote_config scheme %q", u.Scheme)
	}
	if ip != nil && !isLoopback && (ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()) {
		return nil, nil, fmt.Errorf("remote_config blocked private/link-local IP %s", ip.String())
	}

	client := httpClient
	if client == nil {
		client = &http.Client{
			Timeout: 5 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if len(via) > 0 && (!strings.EqualFold(req.URL.Host, via[0].URL.Host) || !strings.EqualFold(req.URL.Scheme, via[0].URL.Scheme)) {
					return errors.New("remote_config blocked cross-host or scheme-downgrade redirect")
				}
				if len(via) >= 3 {
					return errors.New("remote_config exceeded max redirects")
				}
				return nil
			},
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("fetch remote_config: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, fmt.Errorf("remote_config endpoint returned status %d", resp.StatusCode)
	}
	const maxRemoteConfigBytes = 64 * 1024
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRemoteConfigBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(raw) > maxRemoteConfigBytes {
		return nil, nil, errors.New("remote_config payload exceeds 64 KiB cap")
	}
	return p.ParseContent(u.Path, raw)
}

// ParseContent parses raw bytes into an InRepoConfiguration according to file format.
func (p *InRepoConfigParser) ParseContent(filePath string, rawContent []byte) (*InRepoConfiguration, []string, error) {
	if len(rawContent) == 0 {
		return nil, nil, fmt.Errorf("configuration file is empty: %s", filePath)
	}

	var warnings []string
	cfg := &InRepoConfiguration{}

	clean := strings.ToLower(filepath.ToSlash(filePath))
	if strings.HasSuffix(clean, ".json") {
		if err := json.Unmarshal(rawContent, cfg); err != nil {
			return nil, nil, fmt.Errorf("failed to parse JSON config in %s: %w", filePath, err)
		}
	} else if strings.HasSuffix(clean, ".yml") || strings.HasSuffix(clean, ".yaml") {
		if err := yaml.Unmarshal(rawContent, cfg); err != nil {
			return nil, nil, fmt.Errorf("failed to parse YAML config in %s: %w", filePath, err)
		}
	} else {
		// Fallback: try JSON then YAML
		if err := json.Unmarshal(rawContent, cfg); err != nil {
			if yamlErr := yaml.Unmarshal(rawContent, cfg); yamlErr != nil {
				return nil, nil, fmt.Errorf("unrecognized config format in %s: %w", filePath, yamlErr)
			}
		}
	}

	// Semantic Validation & Normalization
	if cfg.ReviewMode != nil {
		mode := ReviewMode(strings.ToLower(string(*cfg.ReviewMode)))
		switch mode {
		case ModeFast, ModeNormal, ModeDeep:
			cfg.ReviewMode = &mode
		default:
			warnings = append(warnings, fmt.Sprintf("invalid review_mode '%s'; defaulting to normal", *cfg.ReviewMode))
			normalized := ModeNormal
			cfg.ReviewMode = &normalized
		}
	}

	if cfg.Strictness != nil {
		str := domain.ModelStrictness(strings.ToUpper(string(*cfg.Strictness)))
		switch str {
		case domain.StrictnessStrict, domain.StrictnessBalanced, domain.StrictnessLenient, domain.StrictnessPermissive:
			cfg.Strictness = &str
		default:
			warnings = append(warnings, fmt.Sprintf("invalid strictness '%s'; defaulting to BALANCED", *cfg.Strictness))
			norm := domain.StrictnessBalanced
			cfg.Strictness = &norm
		}
		if cfg.Sensitivity == nil {
			var s ReviewSensitivity
			switch *cfg.Strictness {
			case domain.StrictnessStrict:
				s = SensitivityStrict
			case domain.StrictnessBalanced:
				s = SensitivityStandard
			case domain.StrictnessLenient, domain.StrictnessPermissive:
				s = SensitivityLenient
			}
			cfg.Sensitivity = &s
		}
	} else if cfg.Sensitivity != nil {
		sens := ReviewSensitivity(strings.ToUpper(string(*cfg.Sensitivity)))
		switch sens {
		case SensitivityLenient, SensitivityStandard, SensitivityStrict, SensitivityPedantic:
			cfg.Sensitivity = &sens
		default:
			warnings = append(warnings, fmt.Sprintf("invalid sensitivity '%s'; defaulting to standard", *cfg.Sensitivity))
			normalized := SensitivityStandard
			cfg.Sensitivity = &normalized
		}
		var str domain.ModelStrictness
		switch *cfg.Sensitivity {
		case SensitivityStrict, SensitivityPedantic:
			str = domain.StrictnessStrict
		case SensitivityStandard:
			str = domain.StrictnessBalanced
		case SensitivityLenient:
			str = domain.StrictnessLenient
		}
		cfg.Strictness = &str
	}

	if cfg.MaxSuggestions != nil && cfg.MaxCommentsPerReview == nil {
		cfg.MaxCommentsPerReview = cfg.MaxSuggestions
	} else if cfg.MaxCommentsPerReview != nil && cfg.MaxSuggestions == nil {
		cfg.MaxSuggestions = cfg.MaxCommentsPerReview
	}

	if cfg.MaxCommentsPerReview != nil {
		if *cfg.MaxCommentsPerReview < 0 {
			warnings = append(warnings, "max_comments_per_review cannot be negative; clamping to 0")
			val := 0
			cfg.MaxCommentsPerReview = &val
			cfg.MaxSuggestions = &val
		} else if *cfg.MaxCommentsPerReview > 100 {
			warnings = append(warnings, "max_comments_per_review exceeds safe ceiling (100); clamping to 100")
			val := 100
			cfg.MaxCommentsPerReview = &val
			cfg.MaxSuggestions = &val
		}
	}

	return cfg, warnings, nil
}

// ExtractFromPatches extracts in-repo configuration from a set of pull request diff patches.
func (p *InRepoConfigParser) ExtractFromPatches(patches []*diff.FilePatch) (*InRepoConfiguration, string, []string, error) {
	for _, patch := range patches {
		targetPath := patch.NewPath
		if targetPath == "" {
			targetPath = patch.OldPath
		}

		if p.IsConfigFilePath(targetPath) {
			var sb strings.Builder
			for _, h := range patch.Hunks {
				for _, l := range h.Lines {
					if l.Type != diff.LineDeletion {
						sb.WriteString(l.Content)
						sb.WriteString("\n")
					}
				}
			}
			content := sb.String()
			if strings.TrimSpace(content) == "" {
				continue
			}

			cfg, warnings, err := p.ParseContent(targetPath, []byte(content))
			if err != nil {
				return nil, targetPath, warnings, err
			}
			return cfg, targetPath, warnings, nil
		}
	}
	return nil, "", nil, nil
}
