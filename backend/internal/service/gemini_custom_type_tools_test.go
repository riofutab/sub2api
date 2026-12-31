//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type customTypeToolsUpstream func(body []byte) *http.Response

func (u customTypeToolsUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	return u(body), nil
}

func (u customTypeToolsUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}

func TestGeminiMessagesCustomTypeTools(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		schema = `{"type":"object","properties":{"path":{"type":"string"}}}`
		other  = `{"type":"object","properties":{"other":{"type":"string"}}}`
	)
	tests := []struct {
		name     string
		tool     string
		want     string
		noSchema bool
	}{
		{name: "top level", tool: `"description":"mine","input_schema":` + schema, want: "path"},
		{name: "top level with a null custom", tool: `"description":"mine","input_schema":` + schema + `,"custom":null`, want: "path"},
		{name: "top level with custom options", tool: `"description":"mine","input_schema":` + schema + `,"custom":{"defer_loading":true}`, want: "path"},
		{name: "nested", tool: `"custom":{"description":"mine","input_schema":` + schema + `}`, want: "path"},
		{name: "nested description, top-level schema", tool: `"input_schema":` + schema + `,"custom":{"description":"mine"}`, want: "path"},
		{name: "top-level description, nested schema", tool: `"description":"mine","custom":{"input_schema":` + schema + `}`, want: "path"},
		{name: "both", tool: `"description":"theirs","input_schema":` + other + `,"custom":{"description":"mine","input_schema":` + schema + `}`, want: "path"},
		{name: "custom options without a schema", tool: `"description":"mine","custom":{"defer_loading":true}`, noSchema: true},
		{name: "no schema", tool: `"description":"mine"`},
		{name: "null schema", tool: `"description":"mine","input_schema":null`},
	}
	for _, stream := range []bool{false, true} {
		for _, tt := range tests {
			name := tt.name + "/buffered"
			if stream {
				name = tt.name + "/streaming"
			}
			t.Run(name, func(t *testing.T) {
				var sent string
				upstream := customTypeToolsUpstream(func(body []byte) *http.Response {
					sent = string(body)
					reply := `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}`
					contentType := "application/json"
					if stream {
						reply, contentType = "data: "+reply+"\n\n", "text/event-stream"
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{contentType}}, Body: io.NopCloser(strings.NewReader(reply))}
				})
				body := `{"model":"gemini-4-hydrogen","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"custom","name":"read_file",` + tt.tool + `}]`
				if stream {
					body += `,"stream":true`
				}
				body += "}"
				svc := NewGeminiMessagesCompatService(nil, nil, nil, nil, nil, nil, upstream, nil, &config.Config{})
				account := &Account{
					ID: 165, Platform: PlatformGemini, Type: AccountTypeAPIKey, Status: StatusActive,
					Credentials: map[string]any{"api_key": "test-gemini-key"},
				}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))

				_, err := svc.Forward(context.Background(), c, account, []byte(body))

				require.NoError(t, err)
				if tt.want == "" && !tt.noSchema {
					require.False(t, gjson.Get(sent, "tools").Exists(), sent)
					return
				}
				declared := gjson.Get(sent, "tools.0.functionDeclarations.0")
				require.Equal(t, "read_file", declared.Get("name").String(), sent)
				require.Equal(t, "mine", declared.Get("description").String(), sent)
				if !tt.noSchema {
					require.True(t, declared.Get("parameters.properties."+tt.want).Exists(), sent)
				}
			})
		}
	}
}
