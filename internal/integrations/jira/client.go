package jira

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Config contains the credentials and settings needed to connect to Jira.
type Config struct {
	BaseURL    string
	Email      string
	APIToken   string
	APIVersion string // e.g. "3"; defaults to "3" when empty
}

// Client handles communication with the Jira REST API.
type Client struct {
	baseURL    *url.URL
	email      string
	apiToken   string
	apiVersion string
	httpClient *http.Client
}

// NewClient creates and configures a Jira API client.
func NewClient(cfg Config) (*Client, error) {
	if cfg.BaseURL == "" {
		return nil, fmt.Errorf("Jira base URL is required")
	}

	if cfg.Email == "" || cfg.APIToken == "" {
		return nil, fmt.Errorf("Jira email and API token are required")
	}

	baseURL, err := url.Parse(strings.TrimRight(cfg.BaseURL, "/"))
	if err != nil {
		return nil, fmt.Errorf("invalid Jira base URL: %w", err)
	}

	if baseURL.Scheme != "https" || baseURL.Host == "" {
		return nil, fmt.Errorf("Jira base URL must be a valid HTTPS URL")
	}

	version := cfg.APIVersion
	if version == "" {
		version = "3"
	}

	return &Client{
		baseURL:    baseURL,
		email:      cfg.Email,
		apiToken:   cfg.APIToken,
		apiVersion: version,
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
	}, nil
}

// APIVersion returns the Jira REST API version this client targets.
func (c *Client) APIVersion() string {
	return c.apiVersion
}

// Get sends an authenticated GET request to Jira and returns its response body.
func (c *Client) Get(
	ctx context.Context,
	path string,
	query url.Values,
) ([]byte, error) {

	endpoint, err := c.baseURL.Parse(strings.TrimLeft(path, "/"))
	if err != nil {
		return nil, fmt.Errorf("invalid Jira API path: %w", err)
	}

	endpoint.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodGet,
		endpoint.String(),
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("creating Jira request: %w", err)
	}

	req.SetBasicAuth(c.email, c.apiToken)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sending Jira request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading Jira response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf(
			"Jira returned HTTP %d: %s",
			resp.StatusCode,
			string(body),
		)
	}

	return body, nil
}
