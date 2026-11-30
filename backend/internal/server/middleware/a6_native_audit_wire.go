package middleware

import (
	"encoding/json"
	"strconv"
)

// Project only terminal, timing and usage fields from the native protocol envelopes. Large generated strings and output arrays
// are consumed in place, including when Gin splits them across writes. No output,
// tool arguments, IDs, or error messages are retained in the trace.
type a6AuditUsage struct {
	Input   *int64 `json:"input_tokens"`
	Output  *int64 `json:"output_tokens"`
	Cached  *int64 `json:"cached_input_tokens"`
	Created *int64 `json:"cache_creation_input_tokens"`
}

type a6WireFields struct {
	event, object, status, responseStatus                     string
	response, responseID, id, delta, failure, responseFailure bool
	chatFinish, contentDelta, messageStop, messageID          bool
	a6AuditUsage
}

type a6Scope uint8

const (
	a6Ignore a6Scope = iota
	a6Root
	a6Response
	a6Usage
	a6InputDetails
	a6Message
	a6Choices
	a6Choice
	a6Delta
	a6ToolCalls
	a6Tool
	a6Function
)

type a6JSONState uint8

const (
	a6ObjectFirst a6JSONState = iota
	a6ObjectKey
	a6Colon
	a6ObjectValue
	a6ObjectComma
	a6ArrayFirst
	a6ArrayValue
	a6ArrayComma
)

type a6JSONLevel struct {
	state a6JSONState
	scope a6Scope
	key   string
}

type a6WireJSON struct {
	a6WireFields
	stack                                                          []a6JSONLevel
	began, bad                                                     bool
	quoted, atom, key, keep, tooLong, nonempty, escaped, hadEscape bool
	hex                                                            int
	buf                                                            []byte
	scope                                                          a6Scope
	field                                                          string
}

func (p *a6WireJSON) reset() {
	*p = a6WireJSON{stack: p.stack[:0], buf: p.buf[:0]}
}
func (p *a6WireJSON) valid() bool {
	return p.began && !p.bad && len(p.stack) == 0 && !p.quoted && !p.atom
}

func (p *a6WireJSON) startValue(kind byte) (a6Scope, string) {
	if len(p.stack) == 0 {
		if p.began || kind != '{' {
			p.bad = true
		}
		p.began = true
		return a6Root, ""
	}
	parent := &p.stack[len(p.stack)-1]
	switch parent.state {
	case a6ObjectValue:
		parent.state = a6ObjectComma
	case a6ArrayValue, a6ArrayFirst:
		parent.state = a6ArrayComma
	default:
		p.bad = true
	}
	scope, key := parent.scope, parent.key
	if key == "error" && kind != 'n' {
		if scope == a6Root {
			p.failure = true
		}
		if scope == a6Response {
			p.responseFailure = true
		}
	}
	return scope, key
}

func (p *a6WireJSON) container(ch byte) {
	root := len(p.stack) == 0
	scope, key := p.startValue(ch)
	child := a6Ignore
	state := a6ArrayFirst
	if ch == '{' {
		state = a6ObjectFirst
		switch {
		case root:
			child = a6Root
		case scope == a6Root && key == "response":
			child = a6Response
			p.response = true
		case scope == a6Root && key == "message":
			child = a6Message
		case scope == a6Choices:
			child = a6Choice
		case (scope == a6Choice || scope == a6Root) && key == "delta":
			child = a6Delta
		case scope == a6ToolCalls:
			child = a6Tool
		case scope == a6Tool && key == "function" || scope == a6Delta && key == "function_call":
			child = a6Function
		case (scope == a6Root || scope == a6Response || scope == a6Message) && key == "usage":
			child = a6Usage
		case scope == a6Usage && (key == "input_tokens_details" || key == "prompt_tokens_details"):
			child = a6InputDetails
		}
	}
	if ch == '[' {
		switch {
		case scope == a6Root && key == "choices":
			child = a6Choices
		case scope == a6Delta && key == "tool_calls":
			child = a6ToolCalls
		}
	}
	// Match encoding/json's maximum nesting depth.
	if len(p.stack) >= 10000 {
		p.bad = true
		return
	}
	p.stack = append(p.stack, a6JSONLevel{state: state, scope: child})
}

func (p *a6WireJSON) beginString() {
	p.quoted, p.key, p.keep, p.tooLong, p.nonempty, p.hadEscape = true, false, false, false, false, false
	p.buf = p.buf[:0]
	if len(p.stack) > 0 {
		f := &p.stack[len(p.stack)-1]
		if f.state == a6ObjectFirst || f.state == a6ObjectKey {
			p.key, p.keep = true, f.scope != a6Ignore
			return
		}
	}
	p.scope, p.field = p.startValue('"')
	p.keep = (p.scope == a6Root || p.scope == a6Response) && (p.field == "type" || p.field == "status" || p.field == "object")
}

func (p *a6WireJSON) remember(ch byte) {
	if p.keep && !p.tooLong {
		// Enough for the longest known key/event written entirely as Unicode escapes.
		if len(p.buf) >= 384 {
			p.tooLong = true
			return
		}
		p.buf = append(p.buf, ch)
	}
}

func (p *a6WireJSON) endString() {
	p.quoted = false
	value := ""
	if p.keep && !p.tooLong {
		if !p.hadEscape {
			value = string(p.buf)
		} else {
			quoted := make([]byte, 0, len(p.buf)+2)
			quoted = append(quoted, '"')
			quoted = append(quoted, p.buf...)
			quoted = append(quoted, '"')
			if json.Unmarshal(quoted, &value) != nil {
				p.bad = true
				return
			}
		}
	}
	if p.key {
		frame := &p.stack[len(p.stack)-1]
		frame.key, frame.state = value, a6Colon
		return
	}
	switch p.scope {
	case a6Root:
		switch p.field {
		case "status":
			p.status = value
		case "object":
			p.object = value
		case "type":
			p.event = value
		case "id":
			p.id = p.nonempty
		case "delta":
			p.delta = p.nonempty
		case "stop_reason":
			p.messageStop = p.nonempty
		}
	case a6Choice:
		if p.field == "finish_reason" && p.nonempty {
			p.chatFinish = true
		}
	case a6Delta:
		switch p.field {
		case "content", "text", "thinking", "partial_json", "reasoning_content", "refusal":
			p.contentDelta = p.contentDelta || p.nonempty
		}
	case a6Function:
		if p.field == "arguments" && p.nonempty {
			p.contentDelta = true
		}

	case a6Message:
		if p.field == "id" {
			p.messageID = p.nonempty
		}

	case a6Response:
		if p.field == "id" {
			p.responseID = p.nonempty
		}
		if p.field == "status" {
			p.responseStatus = value
		}
	}
}

func (p *a6WireJSON) stringByte(ch byte) {
	if p.hex > 0 {
		switch {
		case ch >= '0' && ch <= '9', ch >= 'a' && ch <= 'f', ch >= 'A' && ch <= 'F':
			p.hex--
		default:
			p.bad = true
			return
		}
	} else if p.escaped {
		p.escaped = false
		switch ch {
		case 'u':
			p.hex = 4
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		default:
			p.bad = true
			return
		}
	} else {
		switch {
		case ch == '"':
			p.endString()
			return
		case ch == '\\':
			p.escaped, p.hadEscape = true, true
		case ch < 0x20:
			p.bad = true
			return
		}
	}
	p.nonempty = true
	p.remember(ch)
}

func (p *a6WireJSON) endAtom() {
	p.atom = false
	// Responses counters are nonnegative integers. Unknown or malformed counters
	// stay absent and never acquire a fabricated reported zero.
	if p.tooLong || !json.Valid(p.buf) {
		p.bad = true
		return
	}
	if p.scope != a6Usage && p.scope != a6InputDetails {
		return
	}
	n, err := strconv.ParseInt(string(p.buf), 10, 64)
	if err != nil || n < 0 {
		return
	}
	if p.scope == a6InputDetails {
		switch p.field {
		case "cached_tokens":
			p.Cached = &n
		case "cache_write_tokens", "cache_creation_tokens":
			p.Created = &n
		}
		return
	}
	switch p.field {
	case "input_tokens", "prompt_tokens":
		p.Input = &n
	case "output_tokens", "completion_tokens":
		p.Output = &n
	case "cache_read_input_tokens", "cache_read_tokens", "cached_tokens", "prompt_cache_hit_tokens":
		if p.Cached == nil {
			p.Cached = &n
		}
	case "cache_write_tokens", "cache_creation_input_tokens", "cache_write_input_tokens", "cache_creation_tokens":
		if p.Created == nil {
			p.Created = &n
		}
	}
}

func a6JSONSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }

func (p *a6WireJSON) feed(ch byte) {
	if p.bad {
		return
	}
	if p.quoted {
		p.stringByte(ch)
		return
	}
	if p.atom {
		if !a6JSONSpace(ch) && ch != ',' && ch != ']' && ch != '}' {
			p.remember(ch)
			return
		}
		p.endAtom()
		if p.bad {
			return
		}
	}
	if a6JSONSpace(ch) {
		return
	}
	switch ch {
	case '{', '[':
		p.container(ch)
	case '"':
		p.beginString()
	case ',', ':', '}', ']':
		if len(p.stack) == 0 {
			p.bad = true
			return
		}
		f := &p.stack[len(p.stack)-1]
		switch {
		case ch == ':' && f.state == a6Colon:
			f.state = a6ObjectValue
		case ch == ',' && f.state == a6ObjectComma:
			f.state = a6ObjectKey
		case ch == ',' && f.state == a6ArrayComma:
			f.state = a6ArrayValue
		case ch == '}' && (f.state == a6ObjectFirst || f.state == a6ObjectComma),
			ch == ']' && (f.state == a6ArrayFirst || f.state == a6ArrayComma):
			p.stack = p.stack[:len(p.stack)-1]
		default:
			p.bad = true
		}
	default:
		p.scope, p.field = p.startValue(ch)
		p.atom, p.keep, p.tooLong = true, true, false
		p.buf = p.buf[:0]
		p.remember(ch)
	}
}

// SSE dispatches complete events only on blank lines. Keep the optional event
// name and the JSON projection across arbitrary Write/WriteString boundaries.
type a6WireSSE struct {
	doneBytes                                   int
	doc                                         a6WireJSON
	line                                        [5]byte
	used                                        int
	field                                       byte
	colon, skipSpace, skipLF, hasData, badEvent bool
	event                                       []byte
}

func (s *a6WireSSE) feed(ch byte, emit func(string, *a6WireFields)) {
	if s.skipLF {
		s.skipLF = false
		if ch == '\n' {
			return
		}
	}
	if ch == '\n' || ch == '\r' {
		s.skipLF = ch == '\r'
		if s.used == 0 && !s.colon {
			if s.hasData && !s.badEvent {
				if s.doc.valid() {
					emit(string(s.event), &s.doc.a6WireFields)
				} else if s.doneBytes == len("[DONE]") {
					emit("[DONE]", nil)
				}
			}
			s.doc.reset()
			s.event = s.event[:0]
			s.hasData, s.badEvent, s.doneBytes = false, false, 0
		}
		s.used, s.field, s.colon, s.skipSpace = 0, 0, false, false
		return
	}
	if !s.colon {
		if ch != ':' {
			if s.used < len(s.line) {
				s.line[s.used] = ch
				s.used++
			} else {
				s.used = len(s.line) + 1
			}
			return
		}
		s.colon, s.skipSpace = true, true
		switch {
		case s.used == 4 && string(s.line[:4]) == "data":
			s.field = 'd'
			if s.hasData {
				s.dataByte('\n')
			}
			s.hasData = true
		case s.used == 5 && string(s.line[:5]) == "event":
			s.field = 'e'
			s.event = s.event[:0]
		}
		return
	}
	if s.skipSpace {
		s.skipSpace = false
		if ch == ' ' {
			return
		}
	}
	switch s.field {
	case 'd':
		s.dataByte(ch)
	case 'e':
		if len(s.event) < 96 {
			s.event = append(s.event, ch)
		} else {
			s.badEvent = true
		}
	}
}

// Match the Chat terminal without buffering a supplier response or any content.
func (s *a6WireSSE) dataByte(ch byte) {
	const done = "[DONE]"
	if s.doneBytes >= 0 && s.doneBytes < len(done) && ch == done[s.doneBytes] {
		s.doneBytes++
	} else {
		s.doneBytes = -1
	}
	s.doc.feed(ch)
}
