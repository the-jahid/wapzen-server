package knowledgebases

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// An uploaded image has no text layer to read, so a vision model reads it: it
// copies out the words (a price list, a menu, a screenshot) in their own
// language, and describes what the picture shows when it has none. The chat
// server's src/knowledge-bases/image-text.ts asks the same model the same way.

// ErrImageReadFailed is returned when the model could not be asked. It is not
// the uploader's fault, so the handler answers 502 rather than a field error.
var ErrImageReadFailed = errors.New("the image could not be read right now; try again in a moment")

// ImageReader returns the text of an image, or "" when there is nothing in it
// to index.
type ImageReader func(ctx context.Context, data []byte, mimeType string) (string, error)

var (
	imageReaderMu sync.RWMutex
	imageReader   ImageReader
)

// SetImageReader installs what ExtractText reads images with. Until one is set,
// images are refused as unsupported.
func SetImageReader(reader ImageReader) {
	imageReaderMu.Lock()
	defer imageReaderMu.Unlock()
	imageReader = reader
}

// imageTypes maps an image extension to the content type the model takes.
var imageTypes = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".webp": "image/webp",
	".gif":  "image/gif",
}

// ImageModel is the chat agents' model on the chat server (DEFAULT_MODEL in
// src/chat-agents/chat-agents.types.ts), which reads photos customers send.
const ImageModel = "gpt-6-luna"

// imagePrompt matches IMAGE_PROMPT on the chat server.
var imagePrompt = strings.Join([]string{
	"This image was uploaded to a business knowledge base that a customer-support assistant answers from.",
	"Copy out all text in the image exactly as written, in its original language and reading order. Do not translate or correct it.",
	`Write a table as one row per line, with cells separated by " | ".`,
	"Then, if the image shows something a customer could ask about that its text does not say (products, a map, a diagram), describe it in one or two plain sentences.",
	"If the image has no text, describe what it shows in a few plain sentences.",
	"Reply with only that content: no introduction, no comments, no Markdown.",
}, "\n")

const (
	// Reading a full page of small print takes the model a while.
	imageReadTimeout     = 120 * time.Second
	imageMaxOutputTokens = 16000
)

// NewOpenAIImageReader reads images with OpenAI's Responses API. An empty key
// returns nil, which leaves images unsupported.
func NewOpenAIImageReader(apiKey string) ImageReader {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil
	}
	client := &http.Client{Timeout: imageReadTimeout}
	return func(ctx context.Context, data []byte, mimeType string) (string, error) {
		payload, err := json.Marshal(map[string]any{
			"model":             ImageModel,
			"reasoning":         map[string]string{"effort": "low"},
			"max_output_tokens": imageMaxOutputTokens,
			"input": []map[string]any{{
				"role": "user",
				"content": []map[string]any{
					{"type": "input_text", "text": imagePrompt},
					{
						"type":      "input_image",
						"image_url": "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data),
						"detail":    "high",
					},
				},
			}},
		})
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.openai.com/v1/responses", bytes.NewReader(payload))
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")

		res, err := client.Do(req)
		if err != nil {
			return "", fmt.Errorf("%w (openai: %v)", ErrImageReadFailed, err)
		}
		defer res.Body.Close()
		var body struct {
			Output []struct {
				Type    string `json:"type"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"output"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		decodeErr := json.NewDecoder(res.Body).Decode(&body)
		if res.StatusCode != http.StatusOK {
			detail := res.Status
			if body.Error != nil && body.Error.Message != "" {
				detail = body.Error.Message
			}
			return "", fmt.Errorf("%w (openai: request failed (%d): %s)", ErrImageReadFailed, res.StatusCode, detail)
		}
		if decodeErr != nil {
			return "", fmt.Errorf("%w (openai: unreadable response: %v)", ErrImageReadFailed, decodeErr)
		}
		var text strings.Builder
		for _, item := range body.Output {
			if item.Type != "message" {
				continue
			}
			for _, part := range item.Content {
				if part.Type == "output_text" {
					text.WriteString(part.Text)
				}
			}
		}
		return strings.TrimSpace(text.String()), nil
	}
}

// extractImage asks the installed ImageReader for the image's text.
func extractImage(extension string) extractor {
	return func(data []byte) (string, error) {
		imageReaderMu.RLock()
		reader := imageReader
		imageReaderMu.RUnlock()
		if reader == nil {
			return "", fmt.Errorf("%w: images cannot be read because OPENAI_API_KEY is not set", ErrUnsupportedFileType)
		}
		ctx, cancel := context.WithTimeout(context.Background(), imageReadTimeout)
		defer cancel()
		return reader(ctx, data, imageTypes[extension])
	}
}
