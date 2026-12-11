// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package estimator

import (
	"encoding/json"
	"strings"
	"unicode"
)

// requestPrompt reads an inference request body. It returns the latest user
// message, which is the query the quality predictor scores, and an estimate
// of how many tokens the model reads. For a chat request the model reads the
// whole conversation, not only the latest message. ok is false for a body that
// is neither a chat nor a generate request.
func requestPrompt(body json.RawMessage) (query string, tokens int, ok bool) {
	var request map[string]json.RawMessage
	if err := json.Unmarshal(body, &request); err != nil {
		return "", 0, false
	}
	if messages, found := request["messages"]; found {
		var conversation []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(messages, &conversation); err != nil {
			return "", 0, false
		}
		latestUser := ""
		for _, message := range conversation {
			text := contentText(message.Content)
			tokens += estimateTokens(text)
			query = text
			if strings.EqualFold(message.Role, "user") {
				latestUser = text
			}
		}
		if latestUser != "" {
			query = latestUser
		}
		return query, max(tokens, 1), true
	}
	if prompt, found := request["prompt"]; found {
		var text string
		if err := json.Unmarshal(prompt, &text); err != nil {
			return "", 0, false
		}
		tokens := estimateTokens(text)
		if system, found := request["system"]; found {
			var instructions string
			if err := json.Unmarshal(system, &instructions); err != nil {
				return "", 0, false
			}
			tokens += estimateTokens(instructions)
		}
		return text, max(tokens, 1), true
	}
	return "", 0, false
}

// contentText reads a chat message's content. It is either a string or a list
// of parts such as {"type": "text", "text": "..."}; parts that carry no text,
// such as images, add nothing.
func contentText(content json.RawMessage) string {
	var text string
	if err := json.Unmarshal(content, &text); err == nil {
		return text
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(content, &parts); err != nil {
		return ""
	}
	var builder strings.Builder
	for _, part := range parts {
		if part.Type == "" || part.Type == "text" {
			builder.WriteString(part.Text)
		}
	}
	return builder.String()
}

// estimateTokens approximates a text's token count from its characters: one
// token per Chinese, Japanese or Korean character and one per four other
// characters. The estimator has no tokenizer for the deployed models.
func estimateTokens(text string) int {
	wide, other := 0, 0
	for _, r := range text {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			wide++
		} else {
			other++
		}
	}
	return wide + (other+3)/4
}
