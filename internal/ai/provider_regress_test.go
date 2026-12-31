package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// replies serves one scripted SSE answer per request.
func replies(t *testing.T, rec *recorded, answers ...[]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		n := len(rec.bodies)
		if n > len(answers) {
			http.Error(w, "unexpected request", http.StatusTeapot)
			return
		}
		sse(w, answers[n-1]...)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func claudeStart() string {
	return anthropicEvent("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":10,"output_tokens":1}}}`)
}

func claudeText(s string) []string {
	return []string{claudeStart(),
		anthropicEvent("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
		anthropicEvent("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"`+s+`"}}`),
		anthropicEvent("content_block_stop", `{"type":"content_block_stop","index":0}`),
		anthropicEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`),
		anthropicEvent("message_stop", `{"type":"message_stop"}`)}
}

func oaChunk(delta, finish string) string {
	f := "null"
	if finish != "" {
		f = `"` + finish + `"`
	}
	return `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + f + `}]}` + "\n\n"
}

const oaDone = "data: [DONE]\n\n"

// runAgent asks one question and returns the text and the error of the run.
func runAgent(a *Agent, q string) (text string, tools []*ToolRun, err error) {
	a.Run(context.Background(), ContextInfo{}, q, func(e Event) {
		switch e.Kind {
		case EvTurnEnd:
			text = e.Text
		case EvToolEnd:
			tools = append(tools, e.Tool)
		case EvError:
			err = e.Err
		}
	})
	return text, tools, err
}

// An answer cut in the middle of a tool call (output limit) ends the turn
// and leaves a history the provider accepts.
func TestTruncatedToolCallOpenAI(t *testing.T) {
	var rec recorded
	srv := replies(t, &rec, []string{
		oaChunk(`{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"propose_sql","arguments":"{\"sql\":\"UPDATE a SE"}}]}`, ""),
		oaChunk(`{}`, "length"), oaDone},
		[]string{oaChunk(`{"role":"assistant","content":"fine"}`, "stop"), oaDone},
		[]string{oaChunk(`{"role":"assistant","content":"fine"}`, "stop"), oaDone})
	a := &Agent{Provider: NewOpenAICompat("oa", "", srv.URL), Model: "m", Tools: &Tools{}}
	if _, _, err := runAgent(a, "one"); err != nil {
		t.Fatal(err)
	}
	if len(rec.bodies) != 1 {
		t.Fatalf("a turn cut by the output limit was continued: %d requests", len(rec.bodies))
	}
	if _, _, err := runAgent(a, "two"); err != nil {
		t.Fatal(err)
	}
	for _, m := range rec.bodies[1]["messages"].([]any) {
		calls, _ := m.(map[string]any)["tool_calls"].([]any)
		for _, c := range calls {
			args := c.(map[string]any)["function"].(map[string]any)["arguments"].(string)
			if !json.Valid([]byte(args)) {
				t.Fatalf("invalid arguments sent back to the provider: %s", args)
			}
		}
	}
}

// Providers refuse assistant messages without content: an empty answer must
// not end the conversation.
func TestEmptyAnswerKeepsConversation(t *testing.T) {
	var rec recorded
	srv := replies(t, &rec, []string{claudeStart(),
		anthropicEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`),
		anthropicEvent("message_stop", `{"type":"message_stop"}`)}, claudeText("fine"))
	a := &Agent{Provider: NewAnthropic("an", "k", srv.URL), Tools: &Tools{}}
	_, _, _ = runAgent(a, "one")
	if _, _, err := runAgent(a, "two"); err != nil {
		t.Fatal(err)
	}
	m := rec.bodies[1]["messages"].([]any)[1].(map[string]any)
	if c, _ := m["content"].([]any); m["role"] != "assistant" || len(c) == 0 {
		t.Fatalf("Claude: empty assistant message sent back: %v", m)
	}

	var rec2 recorded
	srv = replies(t, &rec2, []string{oaChunk(`{"role":"assistant","content":""}`, "stop"), oaDone},
		[]string{oaChunk(`{"role":"assistant","content":"fine"}`, "stop"), oaDone})
	a = &Agent{Provider: NewOpenAICompat("oa", "", srv.URL), Model: "m", Tools: &Tools{}}
	_, _, _ = runAgent(a, "one")
	if _, _, err := runAgent(a, "two"); err != nil {
		t.Fatal(err)
	}
	for _, m := range rec2.bodies[1]["messages"].([]any) {
		m := m.(map[string]any)
		if c, _ := m["content"].(string); m["role"] == "assistant" && c == "" {
			t.Fatalf("OpenAI: empty assistant message sent back: %v", m)
		}
	}
}

// Some OpenAI-compatible servers send parallel calls without an index: they
// are different calls, not pieces of one.
func TestParallelCallsWithoutIndex(t *testing.T) {
	call := func(id, name string) string {
		return fmt.Sprintf(`{"id":%q,"type":"function","function":{"name":%q,"arguments":"{\"name\":\"%s\"}"}}`, id, name, id)
	}
	for name, chunks := range map[string][]string{
		"one chunk each": {oaChunk(`{"role":"assistant","tool_calls":[`+call("a", "get_ddl")+`]}`, ""), oaChunk(`{"tool_calls":[`+call("b", "sample_rows")+`]}`, "")},
		"same chunk":     {oaChunk(`{"role":"assistant","tool_calls":[`+call("a", "get_ddl")+`,`+call("b", "sample_rows")+`]}`, "")},
		"index always 0": {oaChunk(`{"role":"assistant","tool_calls":[`+strings.Replace(call("a", "get_ddl"), "{", `{"index":0,`, 1)+`]}`, ""),
			oaChunk(`{"tool_calls":[`+strings.Replace(call("b", "sample_rows"), "{", `{"index":0,`, 1)+`]}`, "")},
	} {
		var rec recorded
		srv := replies(t, &rec, append(chunks, oaChunk(`{}`, "tool_calls"), oaDone))
		turn, err := NewOpenAICompat("oa", "", srv.URL).Stream(context.Background(), Request{Model: "m", Messages: []Message{{Role: RoleUser, Text: "q"}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(turn.Calls) != 2 || turn.Calls[0].Name != "get_ddl" || turn.Calls[1].Name != "sample_rows" ||
			string(turn.Calls[0].Args) != `{"name":"a"}` || string(turn.Calls[1].Args) != `{"name":"b"}` {
			t.Errorf("%s: calls %+v", name, turn.Calls)
		}
	}
}

// Chunks whose id is missing or different belong to the same answer.
func TestChunksWithoutID(t *testing.T) {
	var rec recorded
	srv := replies(t, &rec, []string{oaChunk(`{"role":"assistant","content":"SELECT "}`, ""),
		strings.Replace(oaChunk(`{"content":"1"}`, ""), `"id":"c1"`, `"id":""`, 1),
		strings.Replace(oaChunk(`{"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"get_ddl","arguments":"{}"}}]}`, "tool_calls"), `"id":"c1"`, `"id":"c2"`, 1), oaDone})
	turn, err := NewOpenAICompat("oa", "", srv.URL).Stream(context.Background(), Request{Model: "m", Messages: []Message{{Role: RoleUser, Text: "q"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Text != "SELECT 1" || len(turn.Calls) != 1 {
		t.Fatalf("part of the answer lost: %+v", turn)
	}
}

// Gemini signs its tool calls (extra_content) and DeepSeek wants the reasoning
// of the turns with calls: both refuse the next request without them.
func TestProviderFieldsSentBack(t *testing.T) {
	var rec recorded
	srv := replies(t, &rec, []string{
		oaChunk(`{"role":"assistant","reasoning_content":"I need "}`, ""),
		oaChunk(`{"reasoning_content":"the DDL"}`, ""),
		oaChunk(`{"tool_calls":[{"index":0,"id":"a","type":"function","extra_content":{"google":{"thought_signature":"SIG"}},"function":{"name":"nope","arguments":"{}"}}]}`, "tool_calls"), oaDone},
		[]string{oaChunk(`{"role":"assistant","content":"fine","reasoning_content":"x"}`, "stop"), oaDone},
		[]string{oaChunk(`{"role":"assistant","content":"fine"}`, "stop"), oaDone})
	a := &Agent{Provider: NewOpenAICompat("oa", "", srv.URL), Model: "m", Tools: &Tools{}}
	for _, q := range []string{"one", "two"} {
		if _, _, err := runAgent(a, q); err != nil {
			t.Fatal(err)
		}
	}
	msgs := rec.bodies[2]["messages"].([]any)
	b, _ := json.Marshal(msgs)
	if n := strings.Count(string(b), "reasoning_content"); n != 1 || !strings.Contains(string(b), `"reasoning_content":"I need the DDL"`) {
		t.Errorf("reasoning: %s", b)
	}
	if !strings.Contains(string(b), `"extra_content":{"google":{"thought_signature":"SIG"}}`) {
		t.Errorf("signature lost: %s", b)
	}
}
