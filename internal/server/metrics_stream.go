package server

import (
	"bytes"
	"math"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// chatStreamObserver observes SSE output arrival for streamed Chat Completions
// so Activity can fall back to a proxy-measured decode rate when an upstream
// reports token counts without timing fields. Prefill rate is never estimated
// because request-to-first-token time includes queueing and model loading.
type chatStreamObserver struct {
	start       time.Time
	partialLine []byte
	lastWrite   time.Duration
	firstOutput time.Duration
	lastOutput  time.Duration
	finalOutput int64
	pending     time.Duration
	pendingLen  int
	disabled    bool
	failed      bool
}

func newChatStreamObserver(path string) *chatStreamObserver {
	switch path {
	case "/v1/chat/completions", "/v/chat/completions":
		return &chatStreamObserver{
			start:       time.Now(),
			firstOutput: -1,
			lastOutput:  -1,
			finalOutput: -1,
		}
	default:
		return nil
	}
}

// Header implements exchange.Observer. Only uncompressed SSE responses carry
// the arrival times measured here, and only successful ones are estimated.
func (o *chatStreamObserver) Header(status int, h http.Header) {
	mediaType, _, _ := mime.ParseMediaType(h.Get("Content-Type"))
	encoding := strings.TrimSpace(h.Get("Content-Encoding"))
	if status != http.StatusOK ||
		!strings.EqualFold(mediaType, "text/event-stream") ||
		(encoding != "" && !strings.EqualFold(encoding, "identity")) {
		o.disabled = true
	}
}

// WriteStart implements exchange.WriteObserver. Stamp before the client can
// stretch this write's interval with backpressure.
func (o *chatStreamObserver) WriteStart(p []byte) {
	if o.disabled || o.failed {
		return
	}
	o.pending = time.Since(o.start)
	o.pendingLen = len(p)
}

// Data implements exchange.Observer.
func (o *chatStreamObserver) Data(p []byte) {
	if o.disabled || o.failed {
		return
	}
	o.observe(p, o.pending)
}

// WriteEnd implements exchange.WriteObserver. A failed or short write means
// the observed stream is incomplete, so no estimate may come from it.
func (o *chatStreamObserver) WriteEnd(n int, err error) {
	if o.disabled || o.failed {
		return
	}
	if err != nil || n != o.pendingLen {
		o.failed = true
	}
}

// ResetStreamObserver implements swaputil.StreamObserverResetter.
func (o *chatStreamObserver) ResetStreamObserver() {
	if o.disabled || o.failed {
		return
	}
	o.reset()
}

func (o *chatStreamObserver) reset() {
	o.partialLine = o.partialLine[:0]
	o.lastWrite = 0
	o.firstOutput = -1
	o.lastOutput = -1
	o.finalOutput = -1
}

func (o *chatStreamObserver) observe(data []byte, elapsed time.Duration) {
	o.lastWrite = elapsed
	for len(data) > 0 {
		nl := bytes.IndexByte(data, '\n')
		if nl < 0 {
			o.partialLine = append(o.partialLine, data...)
			return
		}
		line := data[:nl]
		if len(o.partialLine) > 0 {
			o.partialLine = append(o.partialLine, line...)
			line = o.partialLine
		}
		o.observeLine(line, elapsed)
		o.partialLine = o.partialLine[:0]
		data = data[nl+1:]
	}
}

func (o *chatStreamObserver) observeLine(line []byte, elapsed time.Duration) {
	line = bytes.TrimSpace(line)
	if !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	data := bytes.TrimSpace(line[len("data:"):])
	if !gjson.ValidBytes(data) {
		return
	}
	ev := gjson.ParseBytes(data)
	if !ev.IsObject() || ev.Get("error").IsObject() {
		return
	}
	if isFinalUsageChunk(ev) {
		output := ev.Get("usage.completion_tokens")
		o.finalOutput = -1
		if output.Type == gjson.Number && output.Int() >= 0 && output.Float() == float64(output.Int()) {
			o.finalOutput = output.Int()
		}
	}
	if !chatStreamHasOutput(ev) {
		return
	}
	if o.firstOutput < 0 {
		o.firstOutput = elapsed
	}
	o.lastOutput = elapsed
}

// isFinalUsageChunk reports whether ev carries a terminal usage block. OpenAI
// sends usage on a trailing chunk with choices:[], while several local servers
// (Ollama, LM Studio, SGLang, llama-server, TabbyAPI) attach it to the
// finish_reason chunk. Intermediate chunks with non-empty choices and no
// finish_reason are ignored so aborted streams do not yield bogus rates.
func isFinalUsageChunk(ev gjson.Result) bool {
	if !ev.Get("usage").IsObject() {
		return false
	}
	choices := ev.Get("choices")
	if !choices.Exists() || choices.Type == gjson.Null {
		return true
	}
	if !choices.IsArray() {
		return false
	}
	arr := choices.Array()
	if len(arr) == 0 {
		return true
	}
	for _, choice := range arr {
		fr := choice.Get("finish_reason")
		if fr.Type == gjson.String && fr.String() != "" {
			return true
		}
	}
	return false
}

func chatStreamHasOutput(ev gjson.Result) bool {
	for _, choice := range ev.Get("choices").Array() {
		delta := choice.Get("delta")
		if delta.Get("content").String() != "" ||
			delta.Get("reasoning_content").String() != "" ||
			delta.Get("reasoning").String() != "" ||
			delta.Get("refusal").String() != "" ||
			len(delta.Get("tool_calls").Array()) > 0 ||
			len(delta.Get("function_call").Map()) > 0 {
			return true
		}
	}
	return false
}

// applyRateFallback fills an unknown decode rate after native extraction using
// the first-to-last output interval, excluding model loading, queueing, and
// prefill. A final usage chunk is required, even if earlier chunks carried
// partial counts. Reported rates (including zero) and PromptPerSecond are
// never modified.
func (o *chatStreamObserver) applyRateFallback(tokens *TokenMetrics) {
	if o == nil || o.disabled || o.failed {
		return
	}
	if len(o.partialLine) > 0 {
		o.observeLine(o.partialLine, o.lastWrite)
		o.partialLine = nil
	}
	if o.firstOutput < 0 || o.finalOutput < 2 || tokens.TokensPerSecond >= 0 {
		return
	}
	if tokens.OutputTokens >= 2 && o.lastOutput > o.firstOutput {
		if rate := float64(tokens.OutputTokens-1) / (o.lastOutput - o.firstOutput).Seconds(); !math.IsInf(rate, 0) && !math.IsNaN(rate) {
			tokens.TokensPerSecond = rate
		}
	}
}
