package model

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"strings"
)

const (
	// ErrCodeImageInvalid indicates a malformed, unsupported, or oversized image attachment.
	ErrCodeImageInvalid = "ASY-IMG-INVALID"
	// ErrCodeImageUnredacted indicates an unredacted screenshot was passed to ROLE-03 Visual Verifier.
	ErrCodeImageUnredacted = "ASY-EVID-REDACT"
	// MaxImageAttachments bounds how many images may accompany one role request.
	MaxImageAttachments = 4
	// MaxImageBytes bounds decoded size per attached image (4 MiB).
	MaxImageBytes = 4 << 20
	// MaxTotalImageBytes bounds total decoded image bytes across one role request (8 MiB).
	MaxTotalImageBytes = 8 << 20
)

// ImageAttachment carries a single base64-encoded image for multimodal ROLE-01/ROLE-03 calls.
type ImageAttachment struct {
	Label             string `json:"label,omitempty"`
	MediaType         string `json:"mediaType"`
	Data              string `json:"data"`
	RedactionVerified bool   `json:"redactionVerified,omitempty"`
}

// ImageValidationError reports multimodal attachment validation or redaction precondition failures.
type ImageValidationError struct {
	Code    string
	Message string
}

func (e *ImageValidationError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// LoadImageAttachment reads, validates (PNG/JPEG/WebP, <= MaxImageBytes), and base64-encodes an image file.
func LoadImageAttachment(path, label string, redactionVerified bool) (ImageAttachment, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ImageAttachment{}, &ImageValidationError{
			Code:    ErrCodeImageInvalid,
			Message: "image path is required",
		}
	}
	info, err := os.Stat(trimmed)
	if err != nil {
		return ImageAttachment{}, &ImageValidationError{
			Code:    ErrCodeImageInvalid,
			Message: fmt.Sprintf("stat image %s: %v", trimmed, err),
		}
	}
	if info.IsDir() {
		return ImageAttachment{}, &ImageValidationError{
			Code:    ErrCodeImageInvalid,
			Message: fmt.Sprintf("image path %s is a directory", trimmed),
		}
	}
	if info.Size() <= 0 {
		return ImageAttachment{}, &ImageValidationError{
			Code:    ErrCodeImageInvalid,
			Message: fmt.Sprintf("image file %s is empty", trimmed),
		}
	}
	if info.Size() > MaxImageBytes {
		return ImageAttachment{}, &ImageValidationError{
			Code:    ErrCodeImageInvalid,
			Message: fmt.Sprintf("image %s exceeds %d byte limit (%d bytes)", trimmed, MaxImageBytes, info.Size()),
		}
	}

	raw, err := os.ReadFile(trimmed)
	if err != nil {
		return ImageAttachment{}, &ImageValidationError{
			Code:    ErrCodeImageInvalid,
			Message: fmt.Sprintf("read image %s: %v", trimmed, err),
		}
	}
	if len(raw) == 0 || len(raw) > MaxImageBytes {
		return ImageAttachment{}, &ImageValidationError{
			Code:    ErrCodeImageInvalid,
			Message: fmt.Sprintf("image %s has invalid byte length %d", trimmed, len(raw)),
		}
	}

	detected := strings.ToLower(strings.TrimSpace(http.DetectContentType(raw)))
	if !isSupportedImageMIME(detected) {
		return ImageAttachment{}, &ImageValidationError{
			Code:    ErrCodeImageInvalid,
			Message: fmt.Sprintf("unsupported image content type %q for %s (allowed: image/png, image/jpeg, image/webp)", detected, trimmed),
		}
	}

	lbl := strings.TrimSpace(label)
	return ImageAttachment{
		Label:             lbl,
		MediaType:         detected,
		Data:              base64.StdEncoding.EncodeToString(raw),
		RedactionVerified: redactionVerified,
	}, nil
}

// ValidateImageAttachments checks bounds, base64/MIME integrity, and ROLE-03 redaction preconditions.
func ValidateImageAttachments(role RoleID, images []ImageAttachment) ([]ImageAttachment, error) {
	if len(images) == 0 {
		return nil, nil
	}
	if len(images) > MaxImageAttachments {
		return nil, &ImageValidationError{
			Code:    ErrCodeImageInvalid,
			Message: fmt.Sprintf("too many image attachments (%d > max %d)", len(images), MaxImageAttachments),
		}
	}

	normalized := make([]ImageAttachment, 0, len(images))
	totalBytes := 0

	for i, img := range images {
		if role == RoleVisualVerifier && !img.RedactionVerified {
			return nil, &ImageValidationError{
				Code:    ErrCodeImageUnredacted,
				Message: fmt.Sprintf("image attachment #%d (%q) for %s requires redactionVerified=true", i+1, img.Label, role),
			}
		}

		mt := normalizeImageMIME(img.MediaType)
		data := strings.TrimSpace(img.Data)
		if data == "" {
			return nil, &ImageValidationError{
				Code:    ErrCodeImageInvalid,
				Message: fmt.Sprintf("image attachment #%d has empty data", i+1),
			}
		}

		if strings.HasPrefix(strings.ToLower(data), "data:") {
			comma := strings.IndexByte(data, ',')
			if comma <= len("data:") {
				return nil, &ImageValidationError{
					Code:    ErrCodeImageInvalid,
					Message: fmt.Sprintf("image attachment #%d has malformed data URI", i+1),
				}
			}
			header := strings.ToLower(data[len("data:"):comma])
			if !strings.HasSuffix(header, ";base64") {
				return nil, &ImageValidationError{
					Code:    ErrCodeImageInvalid,
					Message: fmt.Sprintf("image attachment #%d data URI must use base64 encoding", i+1),
				}
			}
			uriMIME := normalizeImageMIME(strings.TrimSuffix(header, ";base64"))
			if mt == "" {
				mt = uriMIME
			} else if uriMIME != "" && uriMIME != mt {
				return nil, &ImageValidationError{
					Code:    ErrCodeImageInvalid,
					Message: fmt.Sprintf("image attachment #%d mediaType %q disagrees with data URI %q", i+1, mt, uriMIME),
				}
			}
			data = data[comma+1:]
		}

		compact := strings.NewReplacer("\r", "", "\n", "", " ", "", "\t", "").Replace(data)
		decoded, err := base64.StdEncoding.DecodeString(compact)
		if err != nil {
			return nil, &ImageValidationError{
				Code:    ErrCodeImageInvalid,
				Message: fmt.Sprintf("image attachment #%d invalid base64: %v", i+1, err),
			}
		}
		if len(decoded) == 0 {
			return nil, &ImageValidationError{
				Code:    ErrCodeImageInvalid,
				Message: fmt.Sprintf("image attachment #%d decoded to 0 bytes", i+1),
			}
		}
		if len(decoded) > MaxImageBytes {
			return nil, &ImageValidationError{
				Code:    ErrCodeImageInvalid,
				Message: fmt.Sprintf("image attachment #%d exceeds %d byte limit (%d bytes)", i+1, MaxImageBytes, len(decoded)),
			}
		}
		totalBytes += len(decoded)
		if totalBytes > MaxTotalImageBytes {
			return nil, &ImageValidationError{
				Code:    ErrCodeImageInvalid,
				Message: fmt.Sprintf("total attached images exceed %d byte limit", MaxTotalImageBytes),
			}
		}

		detected := strings.ToLower(strings.TrimSpace(http.DetectContentType(decoded)))
		if !isSupportedImageMIME(detected) {
			return nil, &ImageValidationError{
				Code:    ErrCodeImageInvalid,
				Message: fmt.Sprintf("image attachment #%d detected unsupported MIME %q (allowed: image/png, image/jpeg, image/webp)", i+1, detected),
			}
		}
		if mt == "" {
			mt = detected
		} else if !isSupportedImageMIME(mt) || mt != detected {
			return nil, &ImageValidationError{
				Code:    ErrCodeImageInvalid,
				Message: fmt.Sprintf("image attachment #%d mediaType %q does not match detected image bytes %q", i+1, mt, detected),
			}
		}

		normalized = append(normalized, ImageAttachment{
			Label:             strings.TrimSpace(img.Label),
			MediaType:         mt,
			Data:              base64.StdEncoding.EncodeToString(decoded),
			RedactionVerified: img.RedactionVerified,
		})
	}

	return normalized, nil
}

func normalizeImageMIME(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if semi := strings.IndexByte(s, ';'); semi >= 0 {
		s = strings.TrimSpace(s[:semi])
	}
	if s == "image/jpg" {
		return "image/jpeg"
	}
	return s
}

func isSupportedImageMIME(mt string) bool {
	switch normalizeImageMIME(mt) {
	case "image/png", "image/jpeg", "image/webp":
		return true
	default:
		return false
	}
}
