//go:build acpintegration

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
)

const (
	markerPermission = "REQUEST_E30F"
	markerEdit       = "EDIT_7A83"
	markerShell      = "SHELL_1C8C"
	markerA          = "FIRST_E84A"
	markerNext       = "FOLLOWUP_2D81"
	markerB          = "DISTRACTOR_CFD8"
	markerRestored   = "RESTORED_72BE"
	markerInterrupt  = "INTERRUPT_246B"
	markerAnswer     = "ANSWER_F309"
)

// modelFixture retains only observations. Never log requests or agent output.
type modelFixture struct {
	requests                atomic.Int64
	dir                     string
	codexCommand            string
	edit, shell, permission atomic.Bool
	restored                atomic.Bool
	interrupt               atomic.Pointer[context.CancelFunc]
	sequence                atomic.Int64
}

func (m *modelFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.requests.Add(1)
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil || !json.Valid(body) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	has := func(marker string) bool { return bytes.Contains(body, []byte(marker)) }
	if has(markerRestored) && has(markerA) && has(markerNext) && has(markerAnswer) && !has(markerB) {
		m.restored.Store(true)
	}
	if has(markerInterrupt) {
		if cancel := m.interrupt.Load(); cancel != nil {
			(*cancel)()
		}
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	edit := has(markerEdit) && !m.edit.Swap(true)
	ask := has(markerPermission) && !m.permission.Swap(true)
	shell := has(markerShell) && !m.shell.Swap(true)
	id := m.sequence.Add(1)
	event := func(name string, data object) {
		if name != "" {
			data["type"] = name
			_, _ = fmt.Fprintf(w, "event: %s\n", name)
		}
		payload, _ := json.Marshal(data)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/responses"):
		rid, mid := fmt.Sprintf("resp_%d", id), fmt.Sprintf("msg_%d", id)
		event("response.created", object{"response": object{"id": rid}})
		item := object{"id": mid, "type": "message", "role": "assistant", "status": "completed", "content": []object{}}
		if edit || shell || ask {
			// The tested Codex model advertises exec_command for both operations.
			args := `{"cmd":"printf batonic > terminal.txt","login":false}`
			if edit {
				args = `{"cmd":"printf batonic > edit.txt","login":false}`
				if m.codexCommand != "" {
					data, _ := json.Marshal(object{"cmd": m.codexCommand, "login": false})
					args = string(data)
				}
			}
			if ask {
				args = `{"cmd":"printf test","sandbox_permissions":"require_escalated","justification":"Check permission denial on a fixed test command."}`
			}
			item = object{"id": mid, "call_id": "call_tool", "type": "function_call", "name": "exec_command", "arguments": args}
		}
		event("response.output_item.added", object{"output_index": 0, "item": item})
		if !edit && !shell && !ask {
			event("response.output_text.delta", object{"item_id": mid, "output_index": 0, "content_index": 0, "delta": markerAnswer})
			item["content"] = []object{{"type": "output_text", "text": markerAnswer, "annotations": []string{}}}
		}
		event("response.output_item.done", object{"output_index": 0, "item": item})
		event("response.completed", object{"response": object{"id": rid, "status": "completed", "output": []object{item}, "usage": object{"input_tokens": 20, "output_tokens": 4, "total_tokens": 24}}})
	case strings.HasSuffix(r.URL.Path, "/messages"):
		var request struct{ Model string }
		_ = json.Unmarshal(body, &request)
		event("message_start", object{"message": object{"id": fmt.Sprintf("msg_%d", id), "type": "message", "role": "assistant", "model": request.Model, "content": []object{}, "stop_reason": nil, "usage": object{"input_tokens": 5, "output_tokens": 1}}})
		reason := "end_turn"
		if edit || shell || ask {
			reason = "tool_use"
			name, input := "Write", object{"file_path": m.dir + "/edit.txt", "content": "batonic"}
			if shell {
				name, input = "Bash", object{"command": "printf batonic > terminal.txt"}
			}
			if ask {
				input["file_path"] = m.dir + "/permission.txt"
			}
			args, _ := json.Marshal(input)
			event("content_block_start", object{"index": 0, "content_block": object{"type": "tool_use", "id": "toolu_test", "name": name, "input": object{}}})
			event("content_block_delta", object{"index": 0, "delta": object{"type": "input_json_delta", "partial_json": string(args)}})
		} else {
			event("content_block_start", object{"index": 0, "content_block": object{"type": "text", "text": ""}})
			event("content_block_delta", object{"index": 0, "delta": object{"type": "text_delta", "text": markerAnswer}})
		}
		event("content_block_stop", object{"index": 0})
		event("message_delta", object{"delta": object{"stop_reason": reason, "stop_sequence": nil}, "usage": object{"output_tokens": 5}})
		event("message_stop", object{})
	case strings.HasSuffix(r.URL.Path, "/chat/completions"):
		chunk := func(delta object, reason any) {
			event("", object{"id": fmt.Sprintf("chatcmpl-%d", id), "object": "chat.completion.chunk", "model": "testmock", "choices": []object{{"index": 0, "delta": delta, "finish_reason": reason}}})
		}
		if edit || shell {
			name, args := "write", `{"path":"edit.txt","content":"batonic"}`
			if shell {
				name, args = "bash", `{"command":"printf batonic > terminal.txt"}`
			}
			chunk(object{"role": "assistant", "tool_calls": []object{{"index": 0, "id": "call_tool", "type": "function", "function": object{"name": name, "arguments": args}}}}, nil)
			chunk(object{}, "tool_calls")
		} else {
			chunk(object{"role": "assistant", "content": markerAnswer}, nil)
			chunk(object{}, "stop")
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type object map[string]any
