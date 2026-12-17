package jira

import (
	"strings"
)

// ParseADF converts an Atlassian Document Format document into readable text.
func ParseADF(document *ADFDocument) string {
	if document == nil {
		return ""
	}

	var builder strings.Builder

	for _, node := range document.Content {
		parseNode(node, &builder)
	}

	return strings.TrimSpace(builder.String())
}

// parseNode recursively processes ADF nodes.
func parseNode(node ADFNode, builder *strings.Builder) {
	switch node.Type {

	case "text":
		builder.WriteString(node.Text)

	case "hardBreak":
		builder.WriteString("\n")
	}

	// Process nested nodes.
	for _, child := range node.Content {
		parseNode(child, builder)
	}

	// Add spacing after block-level elements.
	switch node.Type {
	case "paragraph", "heading", "listItem", "blockquote", "codeBlock":
		builder.WriteString("\n")
	}
}
