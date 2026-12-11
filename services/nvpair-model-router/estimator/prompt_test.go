// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package estimator

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRequestPrompt_ReturnsTheLatestUserMessageAndTheTokenCountOfTheWholeConversation(t *testing.T) {
	body := json.RawMessage(`{
		"model": "qwen3.8-27b",
		"messages": [
			{"role": "system", "content": "You are helpful."},
			{"role": "user", "content": "What is 2+2?"},
			{"role": "assistant", "content": "4"},
			{"role": "user", "content": "And times 3?"}
		]
	}`)

	query, tokens, ok := requestPrompt(body)

	assert.True(t, ok)
	assert.Equal(t, "And times 3?", query)
	// The four messages have 16, 12, 1 and 12 characters, which make 4, 3,
	// 1 and 3 tokens: the model reads the whole conversation.
	assert.Equal(t, 11, tokens)
}

func TestRequestPrompt_ReadsTextFromAListOfContentParts(t *testing.T) {
	body := json.RawMessage(`{"messages": [
		{"role": "user", "content": [
			{"type": "text", "text": "Hello"},
			{"type": "image_url", "image_url": {"url": "data:image/png;base64,AAAA"}}
		]}
	]}`)

	query, tokens, ok := requestPrompt(body)

	assert.True(t, ok)
	assert.Equal(t, "Hello", query)
	assert.Equal(t, 2, tokens)
}

func TestRequestPrompt_UsesTheLastMessageWhenNoMessageHasTheUserRole(t *testing.T) {
	body := json.RawMessage(`{"messages": [
		{"role": "system", "content": "You are helpful."},
		{"role": "assistant", "content": "Hello"}
	]}`)

	query, _, ok := requestPrompt(body)

	assert.True(t, ok)
	assert.Equal(t, "Hello", query)
}

func TestRequestPrompt_CountsTheSystemPromptOfAGenerateRequest(t *testing.T) {
	body := json.RawMessage(`{"model": "qwen3.8-27b", "prompt": "Hello", "system": "You are helpful."}`)

	query, tokens, ok := requestPrompt(body)

	assert.True(t, ok)
	assert.Equal(t, "Hello", query)
	assert.Equal(t, 6, tokens)
}

func TestRequestPrompt_RejectsABodyWithoutAPrompt(t *testing.T) {
	reject := func(name, body string) {
		t.Run(name, func(t *testing.T) {
			query, tokens, ok := requestPrompt(json.RawMessage(body))

			assert.False(t, ok)
			assert.Zero(t, query)
			assert.Zero(t, tokens)
		})
	}

	reject("empty object", `{}`)
	reject("model only", `{"model": "qwen3.8-27b"}`)
	reject("prompt that is not text", `{"prompt": [1, 2, 3]}`)
	reject("not an object", `[1, 2, 3]`)
	reject("not JSON", `{"prompt": `)
}

func TestEstimateTokens_CountsOneTokenPerChineseJapaneseOrKoreanCharacter(t *testing.T) {
	assert.Equal(t, 4, estimateTokens("你好世界"))
	assert.Equal(t, 3, estimateTokens("你好ab"))
	assert.Equal(t, 1, estimateTokens("ab"))
	assert.Equal(t, 2, estimateTokens("abcdefgh"))
	assert.Zero(t, estimateTokens(""))
}
