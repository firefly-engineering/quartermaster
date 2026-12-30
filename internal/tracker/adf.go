package tracker

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Jira holds a description and a comment as a tree, the Atlassian Document Format
// (https://developer.atlassian.com/cloud/jira/platform/apis/document/structure/), where every other
// tracker holds markdown.

// adfNode is one node of the tree.
type adfNode struct {
	Type    string         `json:"type"`
	Text    string         `json:"text,omitempty"`
	Attrs   map[string]any `json:"attrs,omitempty"`
	Marks   []adfNode      `json:"marks,omitempty"`
	Content []adfNode      `json:"content,omitempty"`
}

// adfDoc is text as a document: a paragraph per block of lines, its lines kept.
// shortcut: markdown is written as it reads, `**bold**` with its stars, and adfText gives it back,
// but for its blank lines, one between blocks; build the nodes from goldmark's tree if people who read the tickets mind.
func adfDoc(text string) map[string]any {
	var blocks []adfNode
	for block := range strings.SplitSeq(strings.ReplaceAll(text, "\r\n", "\n"), "\n\n") {
		var line []adfNode
		for i, l := range strings.Split(strings.Trim(block, "\n"), "\n") {
			if i > 0 {
				line = append(line, adfNode{Type: "hardBreak"})
			}
			if l != "" { // an empty text node is refused
				line = append(line, adfNode{Type: "text", Text: l})
			}
		}
		if len(line) > 0 {
			blocks = append(blocks, adfNode{Type: "paragraph", Content: line})
		}
	}
	return map[string]any{"type": "doc", "version": 1, "content": blocks}
}

// adfText is a document as markdown, "" for none. A node it does not know gives its content's text,
// so nothing written in one is lost without a word; what a node says in an attribute is read by its type.
func adfText(raw json.RawMessage) string {
	var doc adfNode
	if len(raw) == 0 || json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	return strings.TrimSpace(adfBlocks(doc.Content, "\n\n"))
}

func adfBlocks(nodes []adfNode, sep string) string {
	parts := make([]string, 0, len(nodes))
	for i, n := range nodes {
		if i > 0 && adfInline(n) && adfInline(nodes[i-1]) {
			parts[len(parts)-1] += adfBlock(n)
			continue
		}
		parts = append(parts, adfBlock(n))
	}
	return strings.Join(parts, sep)
}

func adfInline(n adfNode) bool {
	switch n.Type {
	case "text", "hardBreak", "mention", "emoji", "date", "status", "inlineCard", "mediaInline":
		return true
	}
	return false
}

// attr is an attribute of n as text, "" when it has none.
func (n adfNode) attr(name string) string {
	switch v := n.Attrs[name].(type) {
	case nil:
		return ""
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}

func adfBlock(n adfNode) string {
	switch n.Type {
	case "text":
		return adfMarked(n)
	case "hardBreak":
		return "\n"
	case "mention", "status":
		return n.attr("text")
	case "emoji":
		if t := n.attr("text"); t != "" {
			return t
		}
		return n.attr("shortName")
	case "inlineCard", "blockCard", "embedCard":
		return n.attr("url")
	case "date":
		return adfDate(n.attr("timestamp"))
	case "expand", "nestedExpand":
		body := adfBlocks(n.Content, "\n\n")
		if title := n.attr("title"); title != "" {
			return strings.TrimSpace("**" + title + "**\n\n" + body)
		}
		return body
	case "media", "mediaInline":
		return "[attachment " + n.attr("alt") + "]"
	case "rule":
		return "---"
	case "heading":
		level, _ := n.Attrs["level"].(float64)
		return strings.Repeat("#", max(1, min(6, int(level)))) + " " + adfBlocks(n.Content, "")
	case "codeBlock":
		body := adfBlocks(n.Content, "")
		fence := "```"
		for strings.Contains(body, fence) {
			fence += "`"
		}
		return fence + n.attr("language") + "\n" + body + "\n" + fence
	case "blockquote", "panel":
		return "> " + strings.ReplaceAll(adfBlocks(n.Content, "\n\n"), "\n", "\n> ")
	case "bulletList", "orderedList", "taskList", "decisionList":
		items := make([]string, len(n.Content))
		for i, item := range n.Content {
			mark := "- "
			switch {
			case n.Type == "orderedList":
				mark = fmt.Sprintf("%d. ", i+1)
			case item.attr("state") == "DONE":
				mark = "- [x] "
			case item.attr("state") == "TODO":
				mark = "- [ ] "
			}
			items[i] = mark + strings.ReplaceAll(adfBlocks(item.Content, "\n"), "\n", "\n"+strings.Repeat(" ", 2))
		}
		return strings.Join(items, "\n")
	case "table":
		var rows []string
		for i, row := range n.Content {
			var cells, rule strings.Builder
			for _, cell := range row.Content {
				cells.WriteString(" " + strings.ReplaceAll(adfBlocks(cell.Content, " "), "\n", " ") + " |")
				rule.WriteString("---|")
			}
			rows = append(rows, "|"+cells.String())
			if i == 0 {
				rows = append(rows, "|"+rule.String())
			}
		}
		return strings.Join(rows, "\n")
	case "paragraph":
		return adfBlocks(n.Content, "")
	}
	return n.Text + adfBlocks(n.Content, "\n\n")
}

// adfDate is the day of a date node's timestamp, milliseconds since the epoch at midnight UTC, or the
// timestamp as it is when it is no such number.
func adfDate(timestamp string) string {
	ms, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return timestamp
	}
	return time.UnixMilli(ms).UTC().Format(time.DateOnly)
}

// adfMarked is a text node with its marks as markdown.
func adfMarked(n adfNode) string {
	s := n.Text
	for _, m := range n.Marks {
		switch m.Type {
		case "code":
			s = "`" + s + "`"
		case "strong":
			s = "**" + s + "**"
		case "em":
			s = "*" + s + "*"
		case "strike":
			s = "~~" + s + "~~"
		case "link":
			if href := m.attr("href"); href != n.Text {
				s = "[" + s + "](" + href + ")"
			}
		}
	}
	return s
}
