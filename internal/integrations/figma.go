package integrations

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/model"
)

const (
	// DefaultFigmaAPIBaseURL is the canonical Figma REST API base endpoint.
	DefaultFigmaAPIBaseURL = "https://api.figma.com"
	// DefaultFigmaScale is the default PNG export scale factor for Figma frames.
	DefaultFigmaScale = 2.0
)

var pngSignature = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// FigmaConfig configures Figma REST API design imports (SRS §6, PRD-002).
type FigmaConfig struct {
	APIBaseURL string  `json:"apiBaseUrl,omitempty"`
	Token      string  `json:"-"`
	Scale      float64 `json:"scale,omitempty"`
}

// FigmaTarget identifies a Figma file key and optional frame/node IDs parsed from a Figma URL.
type FigmaTarget struct {
	FileKey string   `json:"fileKey"`
	NodeIDs []string `json:"nodeIds,omitempty"`
	RawURL  string   `json:"rawUrl"`
}

// FigmaFrameMetadata describes one imported Figma PNG attachment.
type FigmaFrameMetadata struct {
	FileKey  string `json:"fileKey"`
	NodeID   string `json:"nodeId"`
	Name     string `json:"name,omitempty"`
	ImageURL string `json:"imageUrl,omitempty"`
	Label    string `json:"label"`
	Bytes    int    `json:"bytes"`
}

// FigmaClient fetches PNG design frames from the Figma REST API and returns validated model.ImageAttachment items.
type FigmaClient struct {
	cfg        FigmaConfig
	httpClient *http.Client
}

// LoadFigmaConfigFromEnv reads Figma REST API credentials and endpoint overrides from environment variables.
func LoadFigmaConfigFromEnv(tokenEnvOverride string) FigmaConfig {
	token := ""
	if envName := strings.TrimSpace(tokenEnvOverride); envName != "" {
		token = strings.TrimSpace(os.Getenv(envName))
	}
	if token == "" {
		for _, k := range []string{"FIGMA_TOKEN", "FIGMA_ACCESS_TOKEN", "ASSAY_FIGMA_TOKEN"} {
			if v := strings.TrimSpace(os.Getenv(k)); v != "" {
				token = v
				break
			}
		}
	}
	apiBase := strings.TrimRight(strings.TrimSpace(os.Getenv("ASSAY_FIGMA_API_URL")), "/")
	if apiBase == "" {
		apiBase = DefaultFigmaAPIBaseURL
	}
	return FigmaConfig{
		APIBaseURL: apiBase,
		Token:      token,
		Scale:      DefaultFigmaScale,
	}
}

// MergeFigmaIntegration overlays non-empty fields from assay.config.json integrations.figma onto base.
func MergeFigmaIntegration(base FigmaConfig, cfg *model.FigmaIntegrationConfig) FigmaConfig {
	if cfg == nil {
		return base
	}
	if strings.TrimSpace(cfg.APIBaseURL) != "" {
		base.APIBaseURL = strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	}
	if strings.TrimSpace(cfg.TokenEnv) != "" {
		if tok := strings.TrimSpace(os.Getenv(strings.TrimSpace(cfg.TokenEnv))); tok != "" {
			base.Token = tok
		}
	}
	if cfg.Scale >= 1 && cfg.Scale <= 4 {
		base.Scale = cfg.Scale
	}
	return base
}

// NewFigmaClient constructs a FigmaClient with stdlib HTTP defaults.
func NewFigmaClient(cfg FigmaConfig, httpClient *http.Client) *FigmaClient {
	if strings.TrimSpace(cfg.APIBaseURL) == "" {
		cfg.APIBaseURL = DefaultFigmaAPIBaseURL
	} else {
		cfg.APIBaseURL = strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	}
	if cfg.Scale < 1 || cfg.Scale > 4 {
		cfg.Scale = DefaultFigmaScale
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &FigmaClient{cfg: cfg, httpClient: httpClient}
}

// ParseFigmaURL parses a Figma file/design/proto/board URL and optional node-id query parameter.
func ParseFigmaURL(rawURL string) (FigmaTarget, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return FigmaTarget{}, &ConfigError{Code: ErrCodeConfig, Message: "figma URL cannot be empty"}
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return FigmaTarget{}, &ConfigError{Code: ErrCodeConfig, Message: fmt.Sprintf("invalid Figma URL %q", rawURL)}
	}
	host := strings.ToLower(u.Hostname())
	if host != "figma.com" && !strings.HasSuffix(host, ".figma.com") {
		return FigmaTarget{}, &ConfigError{Code: ErrCodeConfig, Message: fmt.Sprintf("URL host %q is not figma.com", host)}
	}

	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 {
		return FigmaTarget{}, &ConfigError{Code: ErrCodeConfig, Message: fmt.Sprintf("Figma URL %q is missing file key path segment", rawURL)}
	}
	kind := strings.ToLower(parts[0])
	switch kind {
	case "file", "design", "proto", "board":
	default:
		return FigmaTarget{}, &ConfigError{
			Code:    ErrCodeConfig,
			Message: fmt.Sprintf("unsupported Figma URL path kind %q (expected /file/, /design/, /proto/, or /board/)", parts[0]),
		}
	}
	fileKey := strings.TrimSpace(parts[1])
	if fileKey == "" {
		return FigmaTarget{}, &ConfigError{Code: ErrCodeConfig, Message: fmt.Sprintf("Figma URL %q has an empty file key", rawURL)}
	}

	var nodeIDs []string
	seen := map[string]bool{}
	rawNodeParam := strings.TrimSpace(u.Query().Get("node-id"))
	if rawNodeParam != "" {
		for _, part := range strings.Split(rawNodeParam, ",") {
			norm := normalizeFigmaNodeID(part)
			if norm != "" && !seen[norm] {
				seen[norm] = true
				nodeIDs = append(nodeIDs, norm)
			}
		}
	}

	return FigmaTarget{
		FileKey: fileKey,
		NodeIDs: nodeIDs,
		RawURL:  trimmed,
	}, nil
}

func normalizeFigmaNodeID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if !strings.Contains(trimmed, ":") && strings.Contains(trimmed, "-") {
		return strings.ReplaceAll(trimmed, "-", ":")
	}
	return trimmed
}

// FetchDesignAttachments exports PNGs for the requested Figma URL and returns validated ImageAttachments.
func (c *FigmaClient) FetchDesignAttachments(ctx context.Context, rawURL string, maxImages int) ([]model.ImageAttachment, []FigmaFrameMetadata, error) {
	if c == nil {
		return nil, nil, &ConfigError{Code: ErrCodeConfig, Message: "figma client is nil"}
	}
	if strings.TrimSpace(c.cfg.Token) == "" {
		return nil, nil, &ConfigError{Code: ErrCodeConfig, Message: "FIGMA_TOKEN is required to import Figma designs"}
	}

	target, err := ParseFigmaURL(rawURL)
	if err != nil {
		return nil, nil, err
	}

	if maxImages <= 0 || maxImages > model.MaxImageAttachments {
		maxImages = model.MaxImageAttachments
	}

	nodeNames := map[string]string{}
	nodeIDs := append([]string(nil), target.NodeIDs...)
	if len(nodeIDs) == 0 {
		discovered, names, dErr := c.discoverTopFrames(ctx, target.FileKey, maxImages)
		if dErr != nil {
			return nil, nil, dErr
		}
		nodeIDs = discovered
		nodeNames = names
	}
	if len(nodeIDs) > maxImages {
		nodeIDs = nodeIDs[:maxImages]
	}
	if len(nodeIDs) == 0 {
		return nil, nil, fmt.Errorf("figma file %s has no exportable frames or nodes", target.FileKey)
	}

	imgURLs, err := c.fetchRenderedImageURLs(ctx, target.FileKey, nodeIDs)
	if err != nil {
		return nil, nil, err
	}

	attachments := make([]model.ImageAttachment, 0, len(nodeIDs))
	meta := make([]FigmaFrameMetadata, 0, len(nodeIDs))
	for _, nodeID := range nodeIDs {
		imgURL := strings.TrimSpace(imgURLs[nodeID])
		if imgURL == "" {
			return nil, nil, fmt.Errorf("figma image export did not return a URL for node %s", nodeID)
		}
		rawPNG, dErr := c.downloadPNG(ctx, imgURL)
		if dErr != nil {
			return nil, nil, fmt.Errorf("download figma node %s PNG: %w", nodeID, dErr)
		}
		frameName := strings.TrimSpace(nodeNames[nodeID])
		label := fmt.Sprintf("figma:%s:%s", target.FileKey, nodeID)
		if frameName != "" {
			label = fmt.Sprintf("figma:%s (%s)", frameName, nodeID)
		}
		attachments = append(attachments, model.ImageAttachment{
			Label:             label,
			MediaType:         "image/png",
			Data:              base64.StdEncoding.EncodeToString(rawPNG),
			RedactionVerified: false,
		})
		meta = append(meta, FigmaFrameMetadata{
			FileKey:  target.FileKey,
			NodeID:   nodeID,
			Name:     frameName,
			ImageURL: imgURL,
			Label:    label,
			Bytes:    len(rawPNG),
		})
	}

	validated, vErr := model.ValidateImageAttachments(model.RolePlanner, attachments)
	if vErr != nil {
		return nil, nil, vErr
	}
	return validated, meta, nil
}

type figmaNode struct {
	ID       string      `json:"id"`
	Name     string      `json:"name"`
	Type     string      `json:"type"`
	Children []figmaNode `json:"children,omitempty"`
}

func (c *FigmaClient) discoverTopFrames(ctx context.Context, fileKey string, limit int) ([]string, map[string]string, error) {
	endpoint := fmt.Sprintf("%s/v1/files/%s?depth=2", c.cfg.APIBaseURL, url.PathEscape(fileKey))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("build figma file request: %w", err)
	}
	req.Header.Set("X-Figma-Token", c.cfg.Token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("figma GET /v1/files failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, nil, fmt.Errorf("read figma file response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, fmt.Errorf("figma /v1/files returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed struct {
		Document figmaNode `json:"document"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, nil, fmt.Errorf("parse figma file response: %w", err)
	}

	var ids []string
	names := map[string]string{}
	add := func(n figmaNode) {
		id := strings.TrimSpace(n.ID)
		if id == "" || len(ids) >= limit {
			return
		}
		if _, exists := names[id]; exists {
			return
		}
		ids = append(ids, id)
		names[id] = strings.TrimSpace(n.Name)
	}

	for _, page := range parsed.Document.Children {
		for _, child := range page.Children {
			add(child)
			if len(ids) >= limit {
				return ids, names, nil
			}
		}
	}
	if len(ids) == 0 {
		for _, page := range parsed.Document.Children {
			add(page)
			if len(ids) >= limit {
				break
			}
		}
	}
	return ids, names, nil
}

func (c *FigmaClient) fetchRenderedImageURLs(ctx context.Context, fileKey string, nodeIDs []string) (map[string]string, error) {
	q := url.Values{}
	q.Set("ids", strings.Join(nodeIDs, ","))
	q.Set("format", "png")
	q.Set("scale", strconv.FormatFloat(c.cfg.Scale, 'f', -1, 64))

	endpoint := fmt.Sprintf("%s/v1/images/%s?%s", c.cfg.APIBaseURL, url.PathEscape(fileKey), q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build figma images request: %w", err)
	}
	req.Header.Set("X-Figma-Token", c.cfg.Token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("figma GET /v1/images failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read figma images response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("figma /v1/images returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed struct {
		Err    string            `json:"err"`
		Images map[string]string `json:"images"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("parse figma images response: %w", err)
	}
	if strings.TrimSpace(parsed.Err) != "" {
		return nil, fmt.Errorf("figma image export error: %s", parsed.Err)
	}
	return parsed.Images, nil
}

func (c *FigmaClient) downloadPNG(ctx context.Context, imageURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build figma CDN request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d fetching exported PNG", resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, model.MaxImageBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("exported PNG is empty")
	}
	if len(raw) > model.MaxImageBytes {
		return nil, fmt.Errorf("exported PNG exceeds %d byte limit", model.MaxImageBytes)
	}
	if !bytes.HasPrefix(raw, pngSignature) {
		return nil, fmt.Errorf("downloaded payload is not a valid PNG")
	}
	return raw, nil
}
