package agent

import (
	"fmt"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/agentcore"
)

// ContentPartType identifies the kind of a user input block.
type ContentPartType string

const (
	// ContentPartText is a plain text user input block.
	ContentPartText ContentPartType = "text"
	// ContentPartImage is a base64-encoded image user input block.
	ContentPartImage ContentPartType = "image"
)

// ContentPart is one text or image block supplied as user, steer, or follow-up
// input.
type ContentPart struct {
	Type     ContentPartType `json:"type"`
	Text     string          `json:"text,omitempty"`
	Data     string          `json:"data,omitempty"`     // base64-encoded image bytes
	MIMEType string          `json:"mimeType,omitempty"` // e.g. "image/png", "image/jpeg"
}

// TextPart constructs a text ContentPart.
func TextPart(text string) ContentPart {
	return ContentPart{Type: ContentPartText, Text: text}
}

// ImagePart constructs an image ContentPart from base64 data and MIME type.
func ImagePart(data, mimeType string) ContentPart {
	return ContentPart{Type: ContentPartImage, Data: data, MIMEType: mimeType}
}

// validateUserParts validates structured user/steer/follow-up ContentParts and
// converts them into internal agentcore.ContentList blocks.
func validateUserParts(parts []ContentPart) (agentcore.ContentList, error) {
	if len(parts) == 0 {
		return nil, fmt.Errorf("agent: content parts must not be empty")
	}

	out := make(agentcore.ContentList, 0, len(parts))
	hasEffective := false
	for i, p := range parts {
		switch p.Type {
		case ContentPartText:
			out = append(out, agentcore.NewTextContent(p.Text))
			if strings.TrimSpace(p.Text) != "" {
				hasEffective = true
			}
		case ContentPartImage:
			data := strings.TrimSpace(p.Data)
			mime := strings.TrimSpace(p.MIMEType)
			if data == "" {
				return nil, fmt.Errorf("agent: content part[%d] image data must not be empty", i)
			}
			if mime == "" || !strings.HasPrefix(strings.ToLower(mime), "image/") {
				return nil, fmt.Errorf("agent: content part[%d] image mimeType %q must start with \"image/\"", i, p.MIMEType)
			}
			out = append(out, agentcore.NewImageContent(data, mime))
			hasEffective = true
		default:
			return nil, fmt.Errorf("agent: content part[%d] has unknown type %q", i, p.Type)
		}
	}
	if !hasEffective {
		return nil, fmt.Errorf("agent: content parts must contain non-empty text or an image")
	}
	return out, nil
}
