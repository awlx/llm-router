package router

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"
)

type chatCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatPart struct {
	Content   string     `json:"content"`
	Reasoning string     `json:"reasoning"`
	Thinking  string     `json:"reasoning_content"`
	Calls     []chatCall `json:"tool_calls"`
}

type chatAnswer struct {
	Choices []struct {
		Message *chatPart `json:"message"`
		Delta   *chatPart `json:"delta"`
		Finish  string    `json:"finish_reason"`
		Stop    any       `json:"stop_reason"`
	} `json:"choices"`
	Usage *struct {
		Input  int `json:"prompt_tokens"`
		Output int `json:"completion_tokens"`
	} `json:"usage"`
}

type partialCall struct {
	id, name string
	args     strings.Builder
}

// Buffer one JSON response or one SSE record, never a whole text stream.
type messageWriter struct {
	dst                                                  http.ResponseWriter
	header                                               http.Header
	model, reason, block                                 string
	sequence                                             any
	code, index, estimate, output, characters, toolBytes int
	stream, started, done, failed, usage                 bool
	buf                                                  bytes.Buffer
	event                                                bytes.Buffer
	calls                                                map[int]*partialCall
}

const maxMessageBytes = 32 << 20

func messageError(w http.ResponseWriter, code int, detail string) {
	kind := "invalid_request_error"
	switch code {
	case 401:
		kind = "authentication_error"
	case 403:
		kind = "permission_error"
	case 404:
		kind = "not_found_error"
	case 413:
		kind = "request_too_large"
	case 429:
		kind = "rate_limit_error"
	case 529:
		kind = "overloaded_error"
	default:
		if code >= 500 {
			kind = "api_error"
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(object{"type": "error", "error": object{"type": kind, "message": detail}})
}

func (w *messageWriter) Header() http.Header { return w.header }
func (w *messageWriter) WriteHeader(code int) {
	if code >= 200 && w.code == 0 {
		w.code = code
		for _, k := range []string{"Retry-After", selectedHeader, "WWW-Authenticate"} {
			if v := w.header.Get(k); v != "" {
				w.dst.Header().Set(k, v)
			}
		}
	}
}
func (w *messageWriter) count(tokens int) {
	w.done = true
	w.dst.Header().Set("Content-Type", "application/json")
	w.dst.Header().Set("X-Token-Count-Estimated", "true")
	_ = json.NewEncoder(w.dst).Encode(object{"input_tokens": tokens})
}

func (w *messageWriter) fail() {
	if w.failed || w.done {
		return
	}
	w.failed = true
	if !w.started {
		messageError(w.dst, 502, "invalid or incomplete chat completion")
		return
	}
	_ = w.emit("error", object{"error": object{"type": "api_error", "message": "incomplete chat stream"}})
}

func (w *messageWriter) Write(data []byte) (int, error) {
	if w.code == 0 {
		w.WriteHeader(200)
	}
	if w.failed || w.done {
		return len(data), nil
	}
	if w.buf.Len()+len(data) > maxMessageBytes {
		w.fail()
		return len(data), nil
	}
	n, _ := w.buf.Write(data)
	if w.stream && w.code < 300 {
		for !w.done {
			i := bytes.IndexByte(w.buf.Bytes(), '\n')
			if i < 0 {
				break
			}
			line := bytes.TrimSuffix(w.buf.Next(i + 1)[:i], []byte("\r"))
			if err := w.line(line); err != nil {
				w.fail()
				return n, nil
			}
		}
	}
	return n, nil
}

func (w *messageWriter) line(line []byte) error {
	if len(line) > 0 {
		if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if w.event.Len()+len(data) > maxMessageBytes {
				return errors.New("SSE event exceeded limit")
			}
			if w.event.Len() > 0 {
				w.event.WriteByte('\n')
			}
			w.event.Write(bytes.TrimSpace(data))
		}
		return nil
	}
	if w.event.Len() == 0 {
		return nil
	}
	defer w.event.Reset()
	if bytes.Equal(w.event.Bytes(), []byte("[DONE]")) {
		return w.endStream()
	}
	var answer chatAnswer
	if json.Unmarshal(w.event.Bytes(), &answer) != nil || (len(answer.Choices) == 0 && answer.Usage == nil) {
		return errors.New("invalid chat event")
	}
	w.readUsage(answer)
	if len(answer.Choices) == 0 {
		return nil
	}
	choice := answer.Choices[0]
	if !w.started {
		w.started = true
		w.dst.Header().Set("Content-Type", "text/event-stream")
		w.dst.Header().Set("Cache-Control", "no-cache")
		if err := w.emit("message_start", object{"message": w.message([]object{}, nil, 0)}); err != nil {
			return err
		}
	}
	if choice.Delta != nil {
		p := choice.Delta
		if err := w.delta("thinking", p.Thinking+p.Reasoning); err != nil {
			return err
		}
		if err := w.delta("text", p.Content); err != nil {
			return err
		}
		for _, call := range p.Calls {
			if w.calls == nil {
				w.calls = make(map[int]*partialCall)
			}
			if call.Index < 0 || call.Index >= 1024 {
				return errors.New("invalid tool index")
			}
			c := w.calls[call.Index]
			if c == nil {
				c = &partialCall{}
				w.calls[call.Index] = c
			}
			w.toolBytes += len(call.ID) + len(call.Function.Name) + len(call.Function.Arguments)
			if w.toolBytes > maxMessageBytes {
				return errors.New("tool calls exceeded limit")
			}
			c.id += call.ID
			c.name += call.Function.Name
			c.args.WriteString(call.Function.Arguments)
		}
	}
	if choice.Finish != "" {
		w.setStop(choice.Finish, choice.Stop, len(w.calls) > 0)
	}
	return nil
}

func (w *messageWriter) emit(kind string, fields object) error {
	fields["type"] = kind
	data, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w.dst, "event: %s\ndata: %s\n\n", kind, data)
	if f, ok := w.dst.(http.Flusher); ok {
		f.Flush()
	}
	return err
}

func (w *messageWriter) closeBlock() error {
	if w.block == "" {
		return nil
	}
	err := w.emit("content_block_stop", object{"index": w.index})
	w.index++
	w.block = ""
	return err
}

func (w *messageWriter) delta(kind, text string) error {
	if text == "" {
		return nil
	}
	if w.block != kind {
		if err := w.closeBlock(); err != nil {
			return err
		}
		w.block = kind
		if err := w.emit("content_block_start", object{"index": w.index, "content_block": object{"type": kind, kind: ""}}); err != nil {
			return err
		}
	}
	w.characters += utf8.RuneCountInString(text)
	return w.emit("content_block_delta", object{"index": w.index, "delta": object{"type": kind + "_delta", kind: text}})
}

func (w *messageWriter) readUsage(a chatAnswer) {
	if a.Usage != nil {
		w.estimate, w.output, w.usage = a.Usage.Input, a.Usage.Output, true
	}
}
func (w *messageWriter) outputTokens() int {
	if w.usage {
		return w.output
	}
	return (w.characters + w.toolBytes + 3) / 4
}
func (w *messageWriter) setStop(reason string, value any, tools bool) {
	stop, _ := value.(string)
	switch {
	case reason == "length":
		w.reason = "max_tokens"
	case tools || reason == "tool_calls":
		w.reason = "tool_use"
	case reason == "content_filter":
		w.reason = "refusal"
	case stop != "":
		w.reason, w.sequence = "stop_sequence", stop
	default:
		w.reason = "end_turn"
	}
}
func (w *messageWriter) message(content []object, reason any, output int) object {
	var random [16]byte
	rand.Read(random[:])
	return object{"id": "msg_" + hex.EncodeToString(random[:]), "type": "message", "role": "assistant", "model": w.model, "content": content, "stop_reason": reason, "stop_sequence": w.sequence, "usage": object{"input_tokens": w.estimate, "output_tokens": output}}
}

func toolInput(id, name, args string) (json.RawMessage, error) {
	if args == "" {
		args = "{}"
	}
	raw := bytes.TrimSpace([]byte(args))
	if id == "" || name == "" || len(raw) == 0 || raw[0] != '{' || !json.Valid(raw) {
		return nil, errors.New("invalid tool call")
	}
	return raw, nil
}

func (w *messageWriter) endStream() error {
	if !w.started || w.reason == "" {
		return errors.New("missing completion finish reason")
	}
	if err := w.closeBlock(); err != nil {
		return err
	}
	// Parallel OpenAI tool deltas can interleave. Anthropic blocks must not.
	var indices []int
	for i := range w.calls {
		indices = append(indices, i)
	}
	sort.Ints(indices)
	for _, i := range indices {
		c := w.calls[i]
		input, err := toolInput(c.id, c.name, c.args.String())
		if err != nil {
			return err
		}
		w.block = "tool_use"
		if err = w.emit("content_block_start", object{"index": w.index, "content_block": object{"type": "tool_use", "id": c.id, "name": c.name, "input": object{}}}); err != nil {
			return err
		}
		if err = w.emit("content_block_delta", object{"index": w.index, "delta": object{"type": "input_json_delta", "partial_json": string(input)}}); err != nil {
			return err
		}
		if err = w.closeBlock(); err != nil {
			return err
		}
	}
	if err := w.emit("message_delta", object{"delta": object{"stop_reason": w.reason, "stop_sequence": w.sequence}, "usage": object{"input_tokens": w.estimate, "output_tokens": w.outputTokens()}}); err != nil {
		return err
	}
	w.done = true
	return w.emit("message_stop", object{})
}

func (w *messageWriter) finish() {
	if w.done || w.failed {
		return
	}
	if w.code >= 400 {
		var upstream struct {
			Error apiError `json:"error"`
		}
		detail := http.StatusText(w.code)
		if json.Unmarshal(w.buf.Bytes(), &upstream) == nil && upstream.Error.Message != "" {
			detail = upstream.Error.Message
		}
		messageError(w.dst, w.code, detail)
		return
	}
	if w.stream {
		if w.buf.Len() > 0 && w.line(w.buf.Bytes()) != nil {
			w.fail()
			return
		}
		if w.line(nil) != nil || (!w.done && w.endStream() != nil) {
			w.fail()
		}
		return
	}
	var a chatAnswer
	if w.code < 200 || w.code >= 300 || json.Unmarshal(w.buf.Bytes(), &a) != nil || len(a.Choices) == 0 || a.Choices[0].Message == nil {
		w.fail()
		return
	}
	w.readUsage(a)
	choice := a.Choices[0]
	p := choice.Message
	blocks := []object{}
	if text := p.Thinking + p.Reasoning; text != "" {
		blocks = append(blocks, object{"type": "thinking", "thinking": text})
	}
	if p.Content != "" {
		blocks = append(blocks, object{"type": "text", "text": p.Content})
	}
	w.characters = utf8.RuneCountInString(p.Content + p.Thinking + p.Reasoning)
	for _, c := range p.Calls {
		input, err := toolInput(c.ID, c.Function.Name, c.Function.Arguments)
		if err != nil {
			w.fail()
			return
		}
		w.toolBytes += len(input)
		blocks = append(blocks, object{"type": "tool_use", "id": c.ID, "name": c.Function.Name, "input": input})
	}
	w.setStop(choice.Finish, choice.Stop, len(p.Calls) > 0)
	w.dst.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w.dst).Encode(w.message(blocks, w.reason, w.outputTokens()))
}
