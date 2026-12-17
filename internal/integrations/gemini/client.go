// Package gemini is a minimal client for the Google Gemini generateContent
// API, used by the discovery pipeline to extract decision candidates from
// Jira evidence.
package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"tripwireserver/internal/util"
)

// Config holds the Gemini credentials.
type Config struct {
	APIKey string
	Model  string // e.g. "gemini-3.5-flash-lite"; defaults to "gemini-3.5-flash-lite"
}

// Client calls the Gemini REST API.
type Client struct {
	apiKey     string
	model      string
	httpClient *http.Client
}

// NewClient builds a Gemini client. apiKey is required.
func NewClient(cfg Config) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("gemini api key is required")
	}
	model := cfg.Model
	if model == "" {
		// Free-tier model verified working (Dec 2026). gemini-3.8-flash and
		// gemini-4-hydrogen are also free but frequently 503 under load;
		// flash-lite is the most reliable free option for extraction tasks.
		model = "gemini-3.5-flash-lite"
	}
	return &Client{
		apiKey: cfg.APIKey,
		model:  model,
		httpClient: &http.Client{
			Timeout: 60 * time.Second, // generation can be slow on large prompts
		},
	}, nil
}

// request/response shapes for generateContent (only the fields we use).
type generateRequest struct {
	Contents         []content        `json:"contents"`
	GenerationConfig generationConfig `json:"generationConfig"`
}

type content struct {
	Parts []part `json:"parts"`
}

type part struct {
	Text string `json:"text"`
}

type generationConfig struct {
	Temperature      float64 `json:"temperature"`
	ResponseMimeType string  `json:"responseMimeType"`
}

type generateResponse struct {
	Candidates []struct {
		Content struct {
			Parts []part `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// maxAttempts bounds retries for transient Gemini errors (429/5xx — the free
// tier regularly returns 503 "high demand" spikes).
const maxAttempts = 3

// Generate sends a single-turn prompt and returns the model's text output.
// It retries transient failures (rate limits, 5xx) with linear backoff.
func (c *Client) Generate(ctx context.Context, prompt string) (string, error) {
	payload := generateRequest{
		Contents: []content{{Parts: []part{{Text: prompt}}}},
		GenerationConfig: generationConfig{
			Temperature:      0.2, // low temperature: extraction, not creativity
			ResponseMimeType: "application/json",
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshalling gemini request: %w", err)
	}

	url := fmt.Sprintf(
		"https://generativelanguage.googleapis.com/v1beta/models/%s:generateContent?key=%s",
		c.model, c.apiKey,
	)

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		text, retryable, err := c.generateOnce(ctx, url, body)
		if err == nil {
			return text, nil
		}
		lastErr = err
		if !retryable || attempt == maxAttempts {
			break
		}
		wait := time.Duration(attempt) * 5 * time.Second // 5s, then 10s
		util.Warn("gemini transient failure, retrying",
			"attempt", attempt, "retry_in", wait.String(), "error", err)
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(wait):
		}
	}
	return "", lastErr
}

// generateOnce performs a single generateContent call. retryable reports
// whether the failure is transient (429/5xx) and worth retrying.
func (c *Client) generateOnce(ctx context.Context, url string, body []byte) (string, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", false, fmt.Errorf("creating gemini request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", true, fmt.Errorf("calling gemini: %w", err) // network errors are transient
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", false, fmt.Errorf("reading gemini response: %w", err)
	}

	var parsed generateResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return "", false, fmt.Errorf("decoding gemini response (HTTP %d): %w", resp.StatusCode, err)
	}
	if parsed.Error != nil {
		return "", isTransientStatus(resp.StatusCode), fmt.Errorf("gemini error: %s", parsed.Error.Message)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", isTransientStatus(resp.StatusCode),
			fmt.Errorf("gemini returned HTTP %d: %s", resp.StatusCode, string(respBody))
	}
	if len(parsed.Candidates) == 0 || len(parsed.Candidates[0].Content.Parts) == 0 {
		return "", false, fmt.Errorf("gemini returned no content")
	}

	return parsed.Candidates[0].Content.Parts[0].Text, false, nil
}

// isTransientStatus reports whether an HTTP status is worth retrying.
func isTransientStatus(code int) bool {
	return code == http.StatusTooManyRequests || code >= 500
}
