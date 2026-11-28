package modelproxy

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
)

const (
	usageValueLimit = 4 << 10
	sseFieldLimit   = 8
	sseEventLimit   = 64
)

type Usage struct {
	InputTokens      *int64 `json:"input_tokens,omitempty"`
	OutputTokens     *int64 `json:"output_tokens,omitempty"`
	CacheReadTokens  *int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens *int64 `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  *int64 `json:"reasoning_tokens,omitempty"`
}

func (u *Usage) overlay(reported Usage) {
	for _, field := range []struct{ into, from **int64 }{
		{&u.InputTokens, &reported.InputTokens},
		{&u.OutputTokens, &reported.OutputTokens},
		{&u.CacheReadTokens, &reported.CacheReadTokens},
		{&u.CacheWriteTokens, &reported.CacheWriteTokens},
		{&u.ReasoningTokens, &reported.ReasoningTokens},
	} {
		if *field.from != nil {
			*field.into = *field.from
		}
	}
}

type usageFormat struct {
	streamDepths map[string]int
	decode       func([]byte) (Usage, bool)
}

var claudeUsage = usageFormat{
	streamDepths: map[string]int{"message_start": 2, "message_delta": 1},
	decode: func(data []byte) (Usage, bool) {
		var reported struct {
			Input      *int64 `json:"input_tokens"`
			Output     *int64 `json:"output_tokens"`
			CacheRead  *int64 `json:"cache_read_input_tokens"`
			CacheWrite *int64 `json:"cache_creation_input_tokens"`
		}
		if json.Unmarshal(data, &reported) != nil {
			return Usage{}, false
		}
		return Usage{InputTokens: reported.Input, OutputTokens: reported.Output, CacheReadTokens: reported.CacheRead, CacheWriteTokens: reported.CacheWrite}, true
	},
}

var codexUsage = usageFormat{
	streamDepths: map[string]int{"response.completed": 2, "response.incomplete": 2},
	decode: func(data []byte) (Usage, bool) {
		var reported struct {
			Input        *int64 `json:"input_tokens"`
			Output       *int64 `json:"output_tokens"`
			InputDetails struct {
				Cached *int64 `json:"cached_tokens"`
			} `json:"input_tokens_details"`
			OutputDetails struct {
				Reasoning *int64 `json:"reasoning_tokens"`
			} `json:"output_tokens_details"`
		}
		if json.Unmarshal(data, &reported) != nil {
			return Usage{}, false
		}
		return Usage{InputTokens: reported.Input, OutputTokens: reported.Output, CacheReadTokens: reported.InputDetails.Cached, ReasoningTokens: reported.OutputDetails.Reasoning}, true
	},
}

type usageMeter struct {
	format   usageFormat
	stream   bool
	field    []byte
	inValue  bool
	trimNext bool
	lineLen  int
	afterCR  bool
	event    []byte
	value    *usageValue
	usage    Usage
	reported bool
}

func newUsageMeter(format usageFormat, generation bool) *usageMeter {
	if format.decode == nil || !generation {
		return nil
	}
	return &usageMeter{format: format}
}

func (m *usageMeter) observe(resp *http.Response) {
	if m == nil {
		return
	}
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch media {
	case "text/event-stream":
		m.stream = true
	case "application/json":
		m.value = &usageValue{target: 1}
	default:
		return
	}
	resp.Body = &meteredBody{ReadCloser: resp.Body, meter: m}
}

func (m *usageMeter) result() *Usage {
	if m == nil {
		return nil
	}
	m.settle()
	if !m.reported {
		return nil
	}
	return &m.usage
}

func (m *usageMeter) settle() {
	if m.value != nil && m.value.complete {
		if reported, ok := m.format.decode(m.value.captured); ok {
			m.usage.overlay(reported)
			m.reported = true
		}
	}
	m.value = nil
}

func (m *usageMeter) write(p []byte) {
	if !m.stream {
		if m.value != nil {
			m.value.write(p)
		}
		return
	}
	for _, b := range p {
		m.step(b)
	}
}

func (m *usageMeter) step(b byte) {
	if b == '\n' && m.afterCR {
		m.afterCR = false
		return
	}
	m.afterCR = b == '\r'
	if b == '\r' || b == '\n' {
		m.endLine()
		return
	}
	m.lineLen++
	if !m.inValue {
		if b == ':' {
			m.inValue, m.trimNext = true, true
		} else if len(m.field) <= sseFieldLimit {
			m.field = append(m.field, b)
		}
		return
	}
	if m.trimNext {
		m.trimNext = false
		if b == ' ' {
			return
		}
	}
	switch string(m.field) {
	case "event":
		if len(m.event) <= sseEventLimit {
			m.event = append(m.event, b)
		}
	case "data":
		if m.value != nil {
			m.value.step(b)
		}
	}
}

func (m *usageMeter) endLine() {
	switch {
	case m.lineLen == 0:
		m.settle()
	case string(m.field) == "event":
		m.value = nil
		if depth, ok := m.format.streamDepths[string(m.event)]; ok {
			m.value = &usageValue{target: depth}
		}
	case string(m.field) == "data" && m.value != nil:
		m.value.step('\n')
	}
	m.field, m.event = m.field[:0], m.event[:0]
	m.inValue, m.trimNext, m.lineLen = false, false, 0
}

type meteredBody struct {
	io.ReadCloser
	meter *usageMeter
}

func (b *meteredBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.meter.write(p[:n])
	return n, err
}

type usageValue struct {
	target    int
	depth     int
	inString  bool
	escaped   bool
	token     []byte
	plainKey  bool
	keyed     bool
	opening   bool
	capturing bool
	captured  []byte
	complete  bool
	abandoned bool
}

func (v *usageValue) write(p []byte) {
	for _, b := range p {
		v.step(b)
	}
}

func (v *usageValue) step(b byte) {
	if v.complete || v.abandoned {
		return
	}
	if v.capturing {
		if len(v.captured) == usageValueLimit {
			v.abandoned = true
			return
		}
		v.captured = append(v.captured, b)
	}
	if v.inString {
		v.stringByte(b)
		return
	}
	switch b {
	case ' ', '\t', '\r', '\n':
		return
	}
	if v.keyed {
		v.keyed = false
		v.opening = b == ':'
		if v.opening {
			return
		}
	}
	if v.opening {
		v.opening = false
		if b == '{' {
			v.capturing = true
			v.captured = append(v.captured[:0], b)
		}
	}
	switch b {
	case '"':
		v.inString, v.plainKey, v.token = true, true, v.token[:0]
	case '{', '[':
		v.depth++
	case '}', ']':
		v.depth--
		if v.capturing && v.depth == v.target {
			v.capturing, v.complete = false, true
		}
	}
}

func (v *usageValue) stringByte(b byte) {
	const key = "usage"
	switch {
	case v.escaped:
		v.escaped = false
	case b == '\\':
		v.escaped, v.plainKey = true, false
	case b == '"':
		v.inString = false
		v.keyed = !v.capturing && v.plainKey && v.depth == v.target && string(v.token) == key
	case len(v.token) < len(key):
		v.token = append(v.token, b)
	default:
		v.plainKey = false
	}
}
