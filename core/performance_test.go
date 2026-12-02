package core

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestLongResponse(t *testing.T) {
	for _, stream := range []bool{false, true} {
		recorder := httptest.NewRecorder()
		gc, _ := gin.CreateTestContext(recorder)
		gc.Request = httptest.NewRequest("POST", "/", nil)
		events := strings.Repeat("data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello world \"}}\n\n", 2048)
		client := &Client{toolsDisabled: true}
		if err := client.HandleResponse(io.NopCloser(strings.NewReader(events)), stream, gc); err != nil {
			t.Fatal(err)
		}
		var content strings.Builder
		if stream {
			for _, line := range strings.Split(recorder.Body.String(), "\n") {
				if !strings.HasPrefix(line, "data: {") {
					continue
				}
				var chunk struct {
					Choices []struct {
						Delta struct {
							Content string `json:"content"`
						} `json:"delta"`
					} `json:"choices"`
				}
				if err := json.Unmarshal([]byte(line[6:]), &chunk); err != nil {
					t.Fatal(err)
				}
				content.WriteString(chunk.Choices[0].Delta.Content)
			}
		} else {
			var response struct {
				Choices []struct {
					Message struct {
						Content string `json:"content"`
					} `json:"message"`
				} `json:"choices"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			content.WriteString(response.Choices[0].Message.Content)
		}
		if content.String() != strings.Repeat("hello world ", 2048) {
			t.Fatal("response changed")
		}
		if tokens, _ := gc.Get("CompletionTokens"); tokens != 4096 {
			t.Fatalf("tokens = %v", tokens)
		}
	}
}

func BenchmarkLongResponse(b *testing.B) {
	events := strings.Repeat("data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello world \"}}\n\n", 4096)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		gc, _ := gin.CreateTestContext(httptest.NewRecorder())
		gc.Request = httptest.NewRequest("POST", "/", nil)
		if err := (&Client{toolsDisabled: true}).HandleResponse(io.NopCloser(strings.NewReader(events)), false, gc); err != nil {
			b.Fatal(err)
		}
	}
}

func TestLargeResponseEvent(t *testing.T) {
	text := strings.Repeat("xin chào ", 20000)
	event, _ := json.Marshal(map[string]any{
		"type":  "content_block_delta",
		"delta": map[string]string{"type": "thinking_delta", "thinking": text},
	})
	recorder := httptest.NewRecorder()
	gc, _ := gin.CreateTestContext(recorder)
	gc.Request = httptest.NewRequest("POST", "/", nil)
	if err := (&Client{}).HandleResponse(io.NopCloser(strings.NewReader("data: "+string(event)+"\n\n")), false, gc); err != nil {
		t.Fatal(err)
	}
	var response struct {
		Choices []struct {
			Message struct {
				Reasoning string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Choices) != 1 || response.Choices[0].Message.Reasoning != text {
		t.Fatal("large reasoning event was truncated")
	}
}
