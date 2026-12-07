package integrations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/assay-qa/assay/internal/model"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func makeMockPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 15, G: 118, B: 110, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func jsonHTTPResponse(status int, payload any) *http.Response {
	b, _ := json.Marshal(payload)
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(b)),
	}
}

func TestParseFigmaURL(t *testing.T) {
	tests := []struct {
		name      string
		url       string
		wantKey   string
		wantNodes []string
		wantErr   bool
	}{
		{
			name:      "design URL with single hyphen node-id",
			url:       "https://www.figma.com/design/abc123XYZ/Checkout-Flow?node-id=12-34&t=999",
			wantKey:   "abc123XYZ",
			wantNodes: []string{"12:34"},
		},
		{
			name:      "file URL with comma-separated node IDs and duplicate",
			url:       "https://figma.com/file/fileKey99/App?node-id=1-2,3:4,1-2",
			wantKey:   "fileKey99",
			wantNodes: []string{"1:2", "3:4"},
		},
		{
			name:      "design URL without node-id",
			url:       "https://www.figma.com/design/fileOnly1/Dashboard",
			wantKey:   "fileOnly1",
			wantNodes: nil,
		},
		{
			name:    "non-figma host rejected",
			url:     "https://example.com/design/abc/Flow",
			wantErr: true,
		},
		{
			name:    "missing key rejected",
			url:     "https://www.figma.com/design/",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseFigmaURL(tc.url)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q", tc.url)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.FileKey != tc.wantKey {
				t.Fatalf("FileKey = %q, want %q", got.FileKey, tc.wantKey)
			}
			if !reflect.DeepEqual(got.NodeIDs, tc.wantNodes) {
				t.Fatalf("NodeIDs = %v, want %v", got.NodeIDs, tc.wantNodes)
			}
		})
	}
}

func TestFigmaFetchDesignAttachmentsExplicitAndAutoDiscover(t *testing.T) {
	pngBytes := makeMockPNG(t)

	t.Run("requires token with ASY-INT-CONFIG", func(t *testing.T) {
		client := NewFigmaClient(FigmaConfig{}, nil)
		_, _, err := client.FetchDesignAttachments(context.Background(), "https://www.figma.com/design/key1/App?node-id=1-2", 4)
		var cfgErr *ConfigError
		if !errors.As(err, &cfgErr) || cfgErr.Code != ErrCodeConfig {
			t.Fatalf("expected ConfigError %s, got %v", ErrCodeConfig, err)
		}
	})

	t.Run("explicit node-id exports validated PNG", func(t *testing.T) {
		var seenPaths []string
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				seenPaths = append(seenPaths, r.URL.Path+"?"+r.URL.RawQuery)
				if r.URL.Host == "api.figma.com" && r.URL.Path == "/v1/images/abc123" {
					if r.Header.Get("X-Figma-Token") != "figd_secret" {
						t.Fatalf("missing X-Figma-Token header")
					}
					if !strings.Contains(r.URL.Query().Get("ids"), "12:34") {
						t.Fatalf("unexpected ids query: %s", r.URL.RawQuery)
					}
					return jsonHTTPResponse(200, map[string]any{
						"images": map[string]string{
							"12:34": "https://figma-alpha-cdn.example.com/render/12_34.png",
						},
					}), nil
				}
				if r.URL.Host == "figma-alpha-cdn.example.com" {
					return &http.Response{
						StatusCode: 200,
						Header:     http.Header{"Content-Type": []string{"image/png"}},
						Body:       io.NopCloser(bytes.NewReader(pngBytes)),
					}, nil
				}
				t.Fatalf("unexpected request: %s", r.URL.String())
				return nil, nil
			}),
		}

		client := NewFigmaClient(FigmaConfig{Token: "figd_secret", Scale: 2}, httpClient)
		atts, meta, err := client.FetchDesignAttachments(context.Background(), "https://www.figma.com/design/abc123/Checkout?node-id=12-34", 4)
		if err != nil {
			t.Fatalf("FetchDesignAttachments failed: %v", err)
		}
		if len(atts) != 1 || len(meta) != 1 {
			t.Fatalf("expected 1 attachment & metadata, got %d / %d", len(atts), len(meta))
		}
		if atts[0].MediaType != "image/png" || atts[0].Data == "" {
			t.Fatalf("unexpected attachment: %+v", atts[0])
		}
		if meta[0].NodeID != "12:34" || meta[0].Bytes != len(pngBytes) {
			t.Fatalf("unexpected metadata: %+v", meta[0])
		}
		if len(seenPaths) != 2 {
			t.Fatalf("expected 2 HTTP calls (/v1/images + CDN), got %d", len(seenPaths))
		}
	})

	t.Run("omitted node-id auto-discovers frames up to cap", func(t *testing.T) {
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/v1/files/keyNoNode":
					return jsonHTTPResponse(200, map[string]any{
						"document": map[string]any{
							"id": "0:0",
							"children": []map[string]any{
								{
									"id":   "0:1",
									"name": "Page 1",
									"children": []map[string]any{
										{"id": "10:1", "name": "Login"},
										{"id": "10:2", "name": "Checkout"},
										{"id": "10:3", "name": "Ignored Third"},
									},
								},
							},
						},
					}), nil
				case "/v1/images/keyNoNode":
					return jsonHTTPResponse(200, map[string]any{
						"images": map[string]string{
							"10:1": "https://cdn.example.com/10_1.png",
							"10:2": "https://cdn.example.com/10_2.png",
						},
					}), nil
				case "/10_1.png", "/10_2.png":
					return &http.Response{
						StatusCode: 200,
						Body:       io.NopCloser(bytes.NewReader(pngBytes)),
					}, nil
				default:
					t.Fatalf("unexpected path %s", r.URL.Path)
					return nil, nil
				}
			}),
		}

		client := NewFigmaClient(FigmaConfig{Token: "figd_secret"}, httpClient)
		atts, meta, err := client.FetchDesignAttachments(context.Background(), "https://www.figma.com/file/keyNoNode/Web", 2)
		if err != nil {
			t.Fatalf("FetchDesignAttachments failed: %v", err)
		}
		if len(atts) != 2 || meta[0].Name != "Login" || meta[1].Name != "Checkout" {
			t.Fatalf("unexpected discovered frames: %+v", meta)
		}
	})

	t.Run("rejects oversized exported PNG over 4MiB", func(t *testing.T) {
		oversized := append([]byte{}, pngSignature...)
		oversized = append(oversized, bytes.Repeat([]byte{'A'}, model.MaxImageBytes+16)...)
		httpClient := &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/images/bigKey" {
					return jsonHTTPResponse(200, map[string]any{
						"images": map[string]string{"1:1": "https://cdn.example.com/big.png"},
					}), nil
				}
				return &http.Response{
					StatusCode: 200,
					Body:       io.NopCloser(bytes.NewReader(oversized)),
				}, nil
			}),
		}

		client := NewFigmaClient(FigmaConfig{Token: "figd_secret"}, httpClient)
		if _, _, err := client.FetchDesignAttachments(context.Background(), "https://www.figma.com/design/bigKey/Big?node-id=1-1", 1); err == nil {
			t.Fatal("expected error for oversized PNG")
		}
	})
}
