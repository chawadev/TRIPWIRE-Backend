package jira

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ErrNotFound is returned when Jira reports the issue does not exist (404).
// Handlers translate it to HTTP 404.
var ErrNotFound = errors.New("jira issue not found")

// Service contains the business logic for retrieving Jira data.
type Service struct {
	client *Client
}

// NewService creates a Jira service using the supplied client.
func NewService(client *Client) *Service {
	return &Service{client: client}
}

const issueFields = "summary,description,issuetype,status,priority,assignee,labels,duedate,created,updated"

// SearchIssues retrieves Jira issues matching a JQL query, following Jira's
// pagination until every result is collected. An empty jql defaults to
// "order by created DESC" so callers can list recent issues without writing
// JQL. Results are returned in the flattened IssueResponse shape.
func (s *Service) SearchIssues(ctx context.Context, jql string) ([]IssueResponse, error) {
	if strings.TrimSpace(jql) == "" {
		jql = "order by created DESC"
	}

	var all []IssueResponse
	var nextPageToken string

	for {
		params := url.Values{}
		params.Set("jql", jql)
		params.Set("maxResults", "100")
		params.Set("fields", issueFields)
		if nextPageToken != "" {
			params.Set("nextPageToken", nextPageToken)
		}

		body, err := s.client.Get(ctx, s.apiPath("search/jql"), params)
		if err != nil {
			return nil, fmt.Errorf("searching Jira issues: %w", err)
		}

		var response SearchResponse
		if err := json.Unmarshal(body, &response); err != nil {
			return nil, fmt.Errorf("decoding Jira response: %w", err)
		}

		for _, issue := range response.Issues {
			all = append(all, toResponse(issue))
		}

		if response.IsLast {
			break
		}
		if response.NextPageToken == "" {
			return nil, fmt.Errorf("Jira indicated more results but provided no next page token")
		}
		nextPageToken = response.NextPageToken
	}

	if all == nil {
		all = []IssueResponse{}
	}
	return all, nil
}

// GetIssue retrieves a single Jira issue by key (e.g. "NXP-12").
func (s *Service) GetIssue(ctx context.Context, key string) (*IssueResponse, error) {
	params := url.Values{}
	params.Set("fields", issueFields)

	body, err := s.client.Get(ctx, s.apiPath("issue/"+url.PathEscape(key)), params)
	if err != nil {
		if strings.Contains(err.Error(), "HTTP 404") {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("fetching Jira issue %s: %w", key, err)
	}

	var issue Issue
	if err := json.Unmarshal(body, &issue); err != nil {
		return nil, fmt.Errorf("decoding Jira issue %s: %w", key, err)
	}

	resp := toResponse(issue)
	return &resp, nil
}

// GetIssueComments retrieves an issue's comments with bodies flattened to
// plain text. Used by the discovery sync to gather decision evidence.
func (s *Service) GetIssueComments(ctx context.Context, key string) ([]Comment, error) {
	params := url.Values{}
	params.Set("maxResults", "50")
	params.Set("orderBy", "created")

	body, err := s.client.Get(ctx, s.apiPath("issue/"+url.PathEscape(key)+"/comment"), params)
	if err != nil {
		if strings.Contains(err.Error(), "HTTP 404") {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("fetching comments for %s: %w", key, err)
	}

	var raw commentsResponse
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("decoding comments for %s: %w", key, err)
	}

	comments := make([]Comment, 0, len(raw.Comments))
	for _, c := range raw.Comments {
		text := ""
		if c.Body != nil {
			text = ParseADF(c.Body)
		}
		comments = append(comments, Comment{
			ID:      c.ID,
			Author:  c.Author.DisplayName,
			Body:    text,
			Created: c.Created,
			Updated: c.Updated,
		})
	}
	return comments, nil
}

// apiPath builds a versioned Jira REST path. The client owns the API version
// via config, but the service receives it through the client wrapper — see
// client.go's Get which resolves paths relative to the site base URL.
func (s *Service) apiPath(resource string) string {
	return "rest/api/" + s.client.APIVersion() + "/" + resource
}
