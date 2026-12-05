package utils

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"golang.org/x/net/html"
)

// Copyright 2026 oyama forked cotsom

func ParseExportersType(body io.Reader) (string, error) {
	doc, err := html.Parse(body)
	if err != nil {
		return "", fmt.Errorf("не удалось распарсить HTML: %w", err)
	}

	var headerHeading, heading, pageTitle *html.Node
	var walk func(*html.Node, bool)
	walk = func(node *html.Node, inHeader bool) {
		if node.Type == html.ElementNode {
			inHeader = inHeader || node.Data == "header"
			if node.Data == "h1" {
				if heading == nil {
					heading = node
				}
				if inHeader && headerHeading == nil {
					headerHeading = node
				}
			}
			if node.Data == "title" && pageTitle == nil {
				pageTitle = node
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child, inHeader)
		}
	}
	walk(doc, false)

	title := ""
	for _, node := range []*html.Node{headerHeading, heading, pageTitle} {
		if node == nil {
			continue
		}
		title = strings.TrimSpace(exporterHTMLText(node))
		if title != "" {
			break
		}
	}
	if !strings.Contains(strings.ToLower(title), "exporter") {
		return "", fmt.Errorf("page does not identify an exporter")
	}

	return title, nil
}

func exporterHTMLText(node *html.Node) string {
	var text strings.Builder
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.TextNode {
			text.WriteString(node.Data)
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	return text.String()
}

func UnmarshallJsonString(jsonString string) (map[string]interface{}, error) {
	if jsonString == "" {
		return nil, fmt.Errorf("json string is empty")
	}

	jsonString = strings.TrimSpace(jsonString)
	if jsonString == "" {
		return nil, fmt.Errorf("json string is empty after trim")
	}

	var result map[string]interface{}

	if err := json.Unmarshal([]byte(jsonString), &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal JSON: %w", err)
	}

	if result == nil {
		return nil, fmt.Errorf("JSON root is not an object (got null or array/primitive)")
	}

	return result, nil
}

func ExportersExtractCmdline(data map[string]interface{}) (string, bool) {
	if data == nil {
		return "", false
	}

	cmdlineIface, ok := data["cmdline"]
	if !ok || cmdlineIface == nil {
		return "", false
	}

	switch v := cmdlineIface.(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			return v, true
		}
	case []interface{}:
		var sb strings.Builder
		for _, arg := range v {
			if arg != nil {
				sb.WriteString(fmt.Sprintf("%v ", arg))
			}
		}
		result := strings.TrimSpace(sb.String())
		if result != "" {
			return result, true
		}
	default:
		s := fmt.Sprintf("%v", v)
		if strings.TrimSpace(s) != "" {
			return s, true
		}
	}

	return "", false
}
