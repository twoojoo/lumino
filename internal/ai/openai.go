package ai

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/shared"
)

// OpenAICompat talks to any OpenAI Chat Completions compatible endpoint:
// OpenAI, Gemini (OpenAI endpoint), Mistral, Groq, OpenRouter, DeepSeek,
// xAI, Ollama, LM Studio, vLLM, llama.cpp server, LocalAI…
type OpenAICompat struct {
	id     string
	client openai.Client
}

// NewOpenAICompat builds a provider for baseURL. Local servers usually
// accept any non-empty key.
func NewOpenAICompat(id, apiKey, baseURL string) *OpenAICompat {
	if apiKey == "" {
		apiKey = "not-needed"
	}
	opts := []option.RequestOption{option.WithAPIKey(apiKey)}
	if baseURL != "" {
		opts = append(opts, option.WithBaseURL(baseURL))
	}
	return &OpenAICompat{id: id, client: openai.NewClient(opts...)}
}

func (o *OpenAICompat) ID() string { return o.id }

func (o *OpenAICompat) Models(ctx context.Context) ([]string, error) {
	pager := o.client.Models.ListAutoPaging(ctx)
	var out []string
	for pager.Next() {
		out = append(out, pager.Current().ID)
	}
	sort.Strings(out)
	return out, pager.Err()
}

func (o *OpenAICompat) tools(specs []ToolSpec) []openai.ChatCompletionToolUnionParam {
	out := make([]openai.ChatCompletionToolUnionParam, 0, len(specs))
	for _, s := range specs {
		params := shared.FunctionParameters{
			"type":       "object",
			"properties": s.Properties,
		}
		if len(s.Required) > 0 {
			params["required"] = s.Required
		}
		out = append(out, openai.ChatCompletionFunctionTool(shared.FunctionDefinitionParam{
			Name:        s.Name,
			Description: openai.String(s.Description),
			Parameters:  params,
		}))
	}
	return out
}

func (o *OpenAICompat) messages(system string, history []Message) []openai.ChatCompletionMessageParamUnion {
	var out []openai.ChatCompletionMessageParamUnion
	if system != "" {
		out = append(out, openai.SystemMessage(system))
	}
	for _, m := range history {
		switch m.Role {
		case RoleUser:
			out = append(out, openai.UserMessage(m.Text))
		case RoleAssistant:
			var extra openaiExtra
			if x, ok := m.Native.(openaiExtra); ok && m.NativeFrom == o.id {
				extra = x
			}
			a := openai.ChatCompletionAssistantMessageParam{}
			if m.Text != "" {
				a.Content.OfString = openai.String(m.Text)
			} else if len(m.Calls) == 0 { // empty turns are rejected
				a.Content.OfString = openai.String("(no output)")
			}
			for _, c := range m.Calls {
				args := string(c.Args)
				if !json.Valid(c.Args) { // cut by the output limit
					args = "{}"
				}
				call := &openai.ChatCompletionMessageFunctionToolCallParam{
					ID:       c.ID,
					Function: openai.ChatCompletionMessageFunctionToolCallFunctionParam{Name: c.Name, Arguments: args},
				}
				if raw := extra.calls[c.ID]; raw != nil {
					call.SetExtraFields(map[string]any{"extra_content": raw})
				}
				a.ToolCalls = append(a.ToolCalls, openai.ChatCompletionMessageToolCallUnionParam{OfFunction: call})
			}
			if extra.reasoning != "" {
				a.SetExtraFields(map[string]any{"reasoning_content": extra.reasoning})
			}
			out = append(out, openai.ChatCompletionMessageParamUnion{OfAssistant: &a})
		case RoleTool:
			for _, r := range m.Results {
				content := r.Content
				if r.IsError {
					content = "ERROR: " + content
				}
				out = append(out, openai.ToolMessage(content, r.CallID))
			}
		}
	}
	return out
}

// openaiExtra are the fields outside the OpenAI API that a provider wants back
// with the tool calls of a turn: the signatures of Gemini (extra_content of
// each call, by id) and the reasoning of DeepSeek.
type openaiExtra struct {
	reasoning string
	calls     map[string]json.RawMessage
}

// callSlots gives every tool call of a stream its own index: some servers send
// parallel calls without one, or always with 0.
type callSlots struct {
	slot map[int64]int64  // index of the server → ours
	ids  map[int64]string // ours → id
}

func (s *callSlots) index(tc openai.ChatCompletionChunkChoiceDeltaToolCall) int64 {
	if s.slot == nil {
		s.slot, s.ids = map[int64]int64{}, map[int64]string{}
	}
	i, ok := s.slot[tc.Index]
	if other := s.ids[i]; !ok || tc.ID != "" && other != "" && tc.ID != other && tc.Function.Name != "" {
		i = int64(len(s.ids))
		s.slot[tc.Index], s.ids[i] = i, ""
	}
	if s.ids[i] == "" {
		s.ids[i] = tc.ID
	}
	return i
}

func (o *OpenAICompat) Stream(ctx context.Context, req Request, onText func(string)) (*Turn, error) {
	params := openai.ChatCompletionNewParams{
		Model:    shared.ChatModel(req.Model),
		Messages: o.messages(req.System, req.Messages),
	}
	if len(req.Tools) > 0 {
		params.Tools = o.tools(req.Tools)
	}
	if req.MaxTokens > 0 {
		params.MaxCompletionTokens = openai.Int(req.MaxTokens)
	}
	stream := o.client.Chat.Completions.NewStreaming(ctx, params)
	acc := openai.ChatCompletionAccumulator{}
	var slots callSlots
	var reasoning strings.Builder
	extras := map[int64]json.RawMessage{}
	streamID := ""
	for stream.Next() {
		chunk := stream.Current()
		// the accumulator drops the chunks with another id
		if streamID == "" {
			streamID = chunk.ID
		}
		chunk.ID = streamID
		if len(chunk.Choices) > 0 {
			d := &chunk.Choices[0].Delta
			for i := range d.ToolCalls {
				tc := &d.ToolCalls[i]
				tc.Index = slots.index(*tc)
				if x, ok := tc.JSON.ExtraFields["extra_content"]; ok {
					extras[tc.Index] = json.RawMessage(x.Raw())
				}
			}
			var part string
			if json.Unmarshal([]byte(d.JSON.ExtraFields["reasoning_content"].Raw()), &part) == nil {
				reasoning.WriteString(part)
			}
		}
		if !acc.AddChunk(chunk) {
			return nil, errors.New("the provider sent an invalid answer")
		}
		if len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != "" && onText != nil {
			onText(chunk.Choices[0].Delta.Content)
		}
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	turn := Turn{StopReason: "end"}
	if len(acc.Choices) == 0 {
		return &turn, nil
	}
	ch := acc.Choices[0]
	turn.Text = ch.Message.Content
	extra := openaiExtra{calls: map[string]json.RawMessage{}}
	for i, tc := range ch.Message.ToolCalls {
		id := tc.ID
		if id == "" { // some local servers omit ids
			id = newCallID("call")
		}
		args := tc.Function.Arguments
		if args == "" {
			args = "{}"
		}
		if raw := extras[int64(i)]; raw != nil {
			extra.calls[id] = raw
		}
		turn.Calls = append(turn.Calls, ToolCall{ID: id, Name: tc.Function.Name, Args: json.RawMessage(args)})
	}
	if len(turn.Calls) > 0 {
		extra.reasoning = reasoning.String()
		turn.Native = extra
	}
	switch {
	case ch.FinishReason == "length": // the last call may be incomplete
		turn.StopReason = "max_tokens"
	case len(turn.Calls) > 0:
		turn.StopReason = "tool_use"
	case ch.FinishReason == "content_filter":
		turn.StopReason = "refusal"
	}
	return &turn, nil
}
