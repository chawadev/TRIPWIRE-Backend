package jira

// SearchResponse represents the response returned by Jira's issue search API.
type SearchResponse struct {
	Issues        []Issue `json:"issues"`
	IsLast        bool    `json:"isLast"`
	NextPageToken string  `json:"nextPageToken,omitempty"`
}

// Issue represents one Jira issue.
type Issue struct {
	ID     string      `json:"id"`
	Key    string      `json:"key"`
	Fields IssueFields `json:"fields"`
}

// IssueFields contains the fields we request from Jira.
type IssueFields struct {
	Summary     string       `json:"summary"`
	Description *ADFDocument `json:"description"`
	IssueType   IssueType    `json:"issuetype"`
	Status      Status       `json:"status"`
	Priority    *Priority    `json:"priority"`
	Assignee    *User        `json:"assignee"`
	Labels      []string     `json:"labels"`
	DueDate     *string      `json:"duedate"`
	Created     string       `json:"created"`
	Updated     string       `json:"updated"`
}

// IssueType describes the Jira issue type.
type IssueType struct {
	Name string `json:"name"`
}

// Status describes the current Jira workflow status.
type Status struct {
	Name string `json:"name"`
}

// Priority describes the issue priority.
type Priority struct {
	Name string `json:"name"`
}

// User represents a Jira user.
type User struct {
	AccountID   string `json:"accountId"`
	DisplayName string `json:"displayName"`
}

// ADFDocument represents an Atlassian Document Format document.
type ADFDocument struct {
	Type    string    `json:"type"`
	Version int       `json:"version"`
	Content []ADFNode `json:"content"`
}

// ADFNode represents a node inside an ADF document.
type ADFNode struct {
	Type    string    `json:"type"`
	Text    string    `json:"text,omitempty"`
	Content []ADFNode `json:"content,omitempty"`
}

// Comment is a single Jira issue comment, used by the discovery sync.
type Comment struct {
	ID      string `json:"id"`
	Author  string `json:"author"`
	Body    string `json:"body"` // ADF flattened to plain text
	Created string `json:"created"`
	Updated string `json:"updated"`
}

// commentsResponse is the raw shape of GET /issue/{key}/comment.
type commentsResponse struct {
	Comments []struct {
		ID      string       `json:"id"`
		Author  User         `json:"author"`
		Body    *ADFDocument `json:"body"`
		Created string       `json:"created"`
		Updated string       `json:"updated"`
	} `json:"comments"`
}

// IssueResponse is the API-facing shape returned by our own endpoints.
// It flattens the nested Jira fields and converts the ADF description into
// plain text so consumers don't need an ADF renderer.
type IssueResponse struct {
	ID          string   `json:"id"`
	Key         string   `json:"key"`
	Summary     string   `json:"summary"`
	Description string   `json:"description,omitempty"`
	Type        string   `json:"type"`
	Status      string   `json:"status"`
	Priority    string   `json:"priority,omitempty"`
	Assignee    string   `json:"assignee,omitempty"`
	Labels      []string `json:"labels"`
	DueDate     string   `json:"dueDate,omitempty"`
	Created     string   `json:"created"`
	Updated     string   `json:"updated"`
}

// toResponse converts a raw Jira Issue into the API-facing shape.
func toResponse(i Issue) IssueResponse {
	r := IssueResponse{
		ID:      i.ID,
		Key:     i.Key,
		Summary: i.Fields.Summary,
		Type:    i.Fields.IssueType.Name,
		Status:  i.Fields.Status.Name,
		Labels:  i.Fields.Labels,
		Created: i.Fields.Created,
		Updated: i.Fields.Updated,
	}
	if i.Fields.Description != nil {
		r.Description = ParseADF(i.Fields.Description)
	}
	if i.Fields.Priority != nil {
		r.Priority = i.Fields.Priority.Name
	}
	if i.Fields.Assignee != nil {
		r.Assignee = i.Fields.Assignee.DisplayName
	}
	if i.Fields.DueDate != nil {
		r.DueDate = *i.Fields.DueDate
	}
	if r.Labels == nil {
		r.Labels = []string{}
	}
	return r
}
