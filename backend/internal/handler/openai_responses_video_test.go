//go:build unit

package handler

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestResponsesVideoSkipsChatOnlyAccountAfterModelMapping(t *testing.T) {
	gin.SetMode(gin.TestMode)
	accounts := solToolsTestAccounts(false, true)
	accounts[0].Credentials["model_mapping"] = map[string]any{"public-alias": "gpt-4o"}
	accounts[1].Credentials["model_mapping"] = map[string]any{"public-alias": "gpt-6.3-astra"}
	upstream := newAstraProCapturedUpstream(astra200())
	h, _ := newSolToolsFailoverHandler(t, accounts, upstream)
	const body = `{"model":"public-alias","tools":[{"type":"video_read","execution":"client"}],
		"input":[{"role":"user","content":[{"type":"input_text","text":"Describe the clip"},
			{"type":"input_video_reference","execution":"client","video_id":"clip"}]}]}`
	c, rec := newAstraProFailoverContext(t, body)
	h.Responses(c)
	urls, accountsUsed, bodies := upstream.snapshot()
	require.Equal(t, []int64{2}, accountsUsed)
	require.Equal(t, []string{"https://upstream.example/v1/responses"}, urls)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, gjson.Get(body, "tools").Raw, gjson.GetBytes(bodies[0], "tools").Raw)
	// The fork normalizes untyped role items before forwarding; video content must be unchanged.
	expectedInput := strings.Replace(gjson.Get(body, "input").Raw, `"role":"user"`, `"type":"message","role":"user"`, 1)
	require.JSONEq(t, expectedInput, gjson.GetBytes(bodies[0], "input").Raw)
}

func TestResponsesVideoReadClientReplay(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const tools = `[{"type":"video_read","execution":"client"}]`
	const message = `{"type":"message","role":"user","content":[
		{"type":"input_text","text":"What color is the first frame?"},
		{"type":"input_video_reference","execution":"client","video_id":"clip"}
	]}`
	const metadataCall = `{"type":"video_metadata_call","id":"vmc_1","call_id":"call_meta",
		"execution":"client","video_id":"clip"}`
	const metadataOutput = `{"type":"video_metadata_call_output","call_id":"call_meta",
		"execution":"client","output":{
			"width":1,"height":1,"duration_seconds":1,"source_fps":1,"has_audio":false
		}}`
	const readCall = `{"type":"video_read_call","id":"vrc_2","call_id":"call_read",
		"execution":"client","video_id":"clip","status":"completed","start_seconds":0,
		"end_seconds":1,"modalities":["frames"],"frames":{"fps":1},"compression":0.05}`
	const readOutput = `{"type":"video_read_call_output","call_id":"call_read",
		"execution":"client","status":"completed","output":{"frames":[{
			"timestamp_seconds":0,
			"image_url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
		}]}}`
	const answer = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Black"}]}`

	response := func(id, output string) *http.Response {
		body := fmt.Sprintf(`{"id":%q,"object":"response","model":"gpt-6.3-astra","status":"completed",
			"output":[%s],"usage":{"input_tokens":10,"output_tokens":5}}`, id, output)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}
	}

	for _, accountType := range []string{service.AccountTypeOAuth, service.AccountTypeAPIKey} {
		for _, passthrough := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/passthrough=%t", accountType, passthrough), func(t *testing.T) {
				accounts := solToolsTestAccounts(true)
				delete(accounts[0].Credentials, "model_mapping")
				accounts[0].Extra["openai_passthrough"] = passthrough
				endpoint := "https://upstream.example/v1/responses"
				if accountType == service.AccountTypeOAuth {
					accounts[0].Type = accountType
					accounts[0].Credentials = map[string]any{"access_token": "test-token"}
					endpoint = astraProCodexURL
				}
				upstream := newAstraProCapturedUpstream(
					response("resp_meta", metadataCall),
					response("resp_read", readCall),
					response("resp_answer", answer),
				)
				h, _ := newSolToolsFailoverHandler(t, accounts, upstream)

				// Stateless clients replay each returned call and its matching output.
				history := []string{message}
				var developerPrefix string
				for turn, step := range []struct{ expected, reply string }{
					{metadataCall, metadataOutput},
					{readCall, readOutput},
					{answer, ""},
				} {
					input := "[" + strings.Join(history, ",") + "]"
					body := fmt.Sprintf(`{"model":"gpt-6.3-astra","store":false,"stream":false,
						"include":["reasoning.encrypted_content"],"parallel_tool_calls":false,
						"tools":%s,"input":%s}`, tools, input)
					c, rec := newAstraProFailoverContext(t, body)
					h.Responses(c)
					require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
					urls, _, bodies := upstream.snapshot()
					require.Len(t, bodies, turn+1)
					require.Equal(t, endpoint, urls[turn])
					require.JSONEq(t, tools, gjson.GetBytes(bodies[turn], "tools").Raw)
					expected := input
					if accountType == service.AccountTypeOAuth && !passthrough {
						// A full Astra replay carries one stable developer prefix before the client history.
						first := gjson.GetBytes(bodies[turn], "input.0")
						require.Equal(t, "developer", first.Get("role").String())
						require.NotEmpty(t, first.Get("content.0.text").String())
						if turn == 0 {
							developerPrefix = first.Raw
						}
						expected = "[" + developerPrefix + "," + input[1:]
					}
					require.JSONEq(t, expected, gjson.GetBytes(bodies[turn], "input").Raw)
					item := gjson.GetBytes(rec.Body.Bytes(), "output.0").Raw
					require.JSONEq(t, step.expected, item)
					if step.reply != "" {
						history = append(history, item, step.reply)
					}
				}
			})
		}
	}
}
