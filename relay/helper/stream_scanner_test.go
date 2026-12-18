package helper

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type headerCommitWriter struct {
	*httptest.ResponseRecorder
	headerStarted chan struct{}
	once          sync.Once
}

func (w *headerCommitWriter) WriteHeader(code int) {
	// Let the scanner start while the first keepalive snapshots the headers.
	w.once.Do(func() { close(w.headerStarted) })
	w.ResponseRecorder.WriteHeader(code)
}

func TestStreamScannerHandler_RequestKeepAliveHandoff(t *testing.T) {
	settings := operation_setting.GetGeneralSetting()
	previousEnabled, previousInterval := settings.PingIntervalEnabled, settings.PingIntervalSeconds
	settings.PingIntervalEnabled, settings.PingIntervalSeconds = true, 60
	t.Cleanup(func() {
		settings.PingIntervalEnabled, settings.PingIntervalSeconds = previousEnabled, previousInterval
	})

	for _, test := range []struct {
		name        string
		interval    time.Duration
		waitForPing bool
	}{
		{name: "before first keepalive", interval: time.Hour},
		{name: "during header commit", interval: time.Millisecond, waitForPing: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			writer := &headerCommitWriter{
				ResponseRecorder: httptest.NewRecorder(),
				headerStarted:    make(chan struct{}),
			}
			c, _ := gin.CreateTestContext(writer)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			stop := StartStreamKeepAlive(c, test.interval)
			defer stop()
			if test.waitForPing {
				select {
				case <-writer.headerStarted:
				case <-time.After(time.Second):
					t.Fatal("keepalive did not start")
				}
			}

			resp := &http.Response{
				Header: http.Header{
					"X-Reasoning-Included": {"true"},
					"X-Codex-Turn-State":   {"turn-state"},
				},
				Body: io.NopCloser(strings.NewReader("data: chunk\n\ndata: [DONE]\n\n")),
			}
			info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{}}
			var received []string
			StreamScannerHandler(c, resp, info, func(data string, _ *StreamResult) {
				received = append(received, data)
				assert.NoError(t, StringData(c, data))
			})
			stop()

			require.NotNil(t, info.StreamStatus)
			assert.True(t, info.StreamStatus.IsNormalEnd())
			assert.Equal(t, []string{"chunk"}, received)
			assert.True(t, strings.HasSuffix(writer.Body.String(), "data: chunk\n\n"))
			if test.waitForPing {
				assert.True(t, strings.HasPrefix(writer.Body.String(), ": PING\n\n"))
			} else {
				assert.Equal(t, "data: chunk\n\n", writer.Body.String())
				assert.Equal(t, "true", writer.Result().Header.Get("X-Reasoning-Included"))
				assert.Equal(t, "turn-state", writer.Result().Header.Get("X-Codex-Turn-State"))
			}
		})
	}
}

func init() {
	gin.SetMode(gin.TestMode)
	if constant.StreamingTimeout == 0 {
		constant.StreamingTimeout = 30
	}
}

func setupStreamTest(t *testing.T, body io.Reader) (*gin.Context, *http.Response, *relaycommon.RelayInfo) {
	t.Helper()

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	resp := &http.Response{
		Body: io.NopCloser(body),
	}

	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{},
	}

	return c, resp, info
}

func buildSSEBody(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "data: {\"id\":%d,\"choices\":[{\"delta\":{\"content\":\"token_%d\"}}]}\n", i, i)
	}
	b.WriteString("data: [DONE]\n")
	return b.String()
}

// ---------- Basic correctness ----------

func TestStreamScannerHandler_NilInputs(t *testing.T) {
	t.Parallel()

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)

	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{}}

	StreamScannerHandler(c, nil, info, func(data string, sr *StreamResult) {})
	StreamScannerHandler(c, &http.Response{Body: io.NopCloser(strings.NewReader(""))}, info, nil)
}

func TestNewStreamScanner_AllowsLargeStreamLine(t *testing.T) {
	oldBufferMB := constant.StreamScannerMaxBufferMB
	constant.StreamScannerMaxBufferMB = 1
	t.Cleanup(func() {
		constant.StreamScannerMaxBufferMB = oldBufferMB
	})

	payload := strings.Repeat("x", 128<<10)
	scanner := NewStreamScanner(strings.NewReader("data: " + payload + "\n"))
	scanner.Split(bufio.ScanLines)

	require.True(t, scanner.Scan())
	assert.Equal(t, "data: "+payload, scanner.Text())
	require.NoError(t, scanner.Err())
}

func TestStreamScannerHandler_EmptyBody(t *testing.T) {
	t.Parallel()

	c, resp, info := setupStreamTest(t, strings.NewReader(""))

	var called atomic.Bool
	StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {
		called.Store(true)
	})

	assert.False(t, called.Load(), "handler should not be called for empty body")
}

func TestStreamScannerHandler_1000Chunks(t *testing.T) {
	t.Parallel()

	const numChunks = 1000
	body := buildSSEBody(numChunks)
	c, resp, info := setupStreamTest(t, strings.NewReader(body))

	var count atomic.Int64
	StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {
		count.Add(1)
	})

	assert.Equal(t, int64(numChunks), count.Load())
	assert.Equal(t, numChunks, info.ReceivedResponseCount)
}

func TestStreamScannerHandler_OrderPreserved(t *testing.T) {
	t.Parallel()

	const numChunks = 500
	body := buildSSEBody(numChunks)
	c, resp, info := setupStreamTest(t, strings.NewReader(body))

	var mu sync.Mutex
	received := make([]string, 0, numChunks)

	StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {
		mu.Lock()
		received = append(received, data)
		mu.Unlock()
	})

	require.Equal(t, numChunks, len(received))
	for i := range numChunks {
		expected := fmt.Sprintf("{\"id\":%d,\"choices\":[{\"delta\":{\"content\":\"token_%d\"}}]}", i, i)
		assert.Equal(t, expected, received[i], "chunk %d out of order", i)
	}
}

func TestStreamScannerHandler_DoneStopsScanner(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name string
		line string
		want []string
	}{
		{name: "bare", line: "[DONE]", want: []string{"before"}},
		{name: "bare with whitespace", line: " \t[DONE] \t\r", want: []string{"before"}},
		{name: "data prefixed", line: "data: [DONE]", want: []string{"before"}},
		{name: "data without space", line: "data:[DONE]", want: []string{"before"}},
		{name: "data with whitespace", line: "data: \t[DONE] \t\r", want: []string{"before"}},
		{name: "bare prefix is not done", line: "[DONE]extra", want: []string{"before", "after"}},
		{name: "data prefix is not done", line: "data: [DONE]extra", want: []string{"before", "[DONE]extra", "after"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := "data: before\n" + test.line + "\ndata: after\ndata: [DONE]\n"
			c, resp, info := setupStreamTest(t, strings.NewReader(body))
			info.DisablePing = true

			var received []string
			StreamScannerHandler(c, resp, info, func(data string, _ *StreamResult) {
				received = append(received, data)
			})

			assert.Equal(t, test.want, received)
			require.NotNil(t, info.StreamStatus)
			assert.Equal(t, relaycommon.StreamEndReasonDone, info.StreamStatus.EndReason)
			assert.NoError(t, info.StreamStatus.EndError)
			assert.Equal(t, len(test.want), info.ReceivedResponseCount)
		})
	}
}

func TestStreamScannerHandler_StopStopsStream(t *testing.T) {
	t.Parallel()

	const numChunks = 200
	body := buildSSEBody(numChunks)
	c, resp, info := setupStreamTest(t, strings.NewReader(body))

	const stopAt int64 = 50
	var count atomic.Int64
	StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {
		n := count.Add(1)
		if n >= stopAt {
			sr.Stop(fmt.Errorf("fatal at %d", n))
		}
	})

	assert.Equal(t, stopAt, count.Load())
	require.NotNil(t, info.StreamStatus)
	assert.Equal(t, relaycommon.StreamEndReasonHandlerStop, info.StreamStatus.EndReason)
}

func TestStreamScannerHandler_SkipsNonDataLines(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	b.WriteString(": comment line\n")
	b.WriteString("event: message\n")
	b.WriteString("id: 12345\n")
	b.WriteString("retry: 5000\n")
	for i := range 100 {
		fmt.Fprintf(&b, "data: payload_%d\n", i)
		b.WriteString(": interleaved comment\n")
	}
	b.WriteString("data: [DONE]\n")

	c, resp, info := setupStreamTest(t, strings.NewReader(b.String()))

	var count atomic.Int64
	StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {
		count.Add(1)
	})

	assert.Equal(t, int64(100), count.Load())
}

func TestStreamScannerHandler_DataWithExtraSpaces(t *testing.T) {
	t.Parallel()

	body := "data:   {\"trimmed\":true}  \ndata: [DONE]\n"
	c, resp, info := setupStreamTest(t, strings.NewReader(body))

	var got string
	StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {
		got = data
	})

	assert.Equal(t, "{\"trimmed\":true}", got)
}

// TestStreamScannerHandler_ClientCancelAbortsUpstreamAndReturns pins the
// disconnect contract: when the client goes away, the handler must return
// promptly (all goroutines joined, so the gin.Context can never leak into a
// pooled reuse), the upstream body must be closed to stop token generation,
// and no data received after the disconnect may be processed or written.
func TestStreamScannerHandler_ClientCancelAbortsUpstreamAndReturns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pr.Close()
		_ = pw.Close()
	})

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)

	resp := &http.Response{Body: pr}
	info := &relaycommon.RelayInfo{
		DisablePing: true,
		ChannelMeta: &relaycommon.ChannelMeta{},
	}

	var count atomic.Int64
	firstHandled := make(chan struct{})
	done := make(chan struct{})
	go func() {
		StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {
			count.Add(1)
			_ = StringData(c, data)
			if data == "first" {
				close(firstHandled)
			}
		})
		close(done)
	}()

	_, err := fmt.Fprint(pw, "data: first\n")
	require.NoError(t, err)

	select {
	case <-firstHandled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first chunk")
	}

	cancel()

	// The handler must return without any further upstream input: cleanup
	// closes resp.Body, which unblocks the scanner goroutine.
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return after client disconnect")
	}

	// Upstream read side must be closed so the provider stops generating
	// (and billing) for a request nobody is listening to.
	_, err = fmt.Fprint(pw, "data: second\n")
	require.ErrorIs(t, err, io.ErrClosedPipe, "upstream body should be closed after client disconnect")

	assert.Equal(t, int64(1), count.Load(), "no chunk after disconnect should be processed")
	require.NotNil(t, info.StreamStatus)
	assert.Equal(t, relaycommon.StreamEndReasonClientGone, info.StreamStatus.EndReason)

	body := recorder.Body.String()
	assert.Contains(t, body, "first")
	assert.NotContains(t, body, "second")
}

// ---------- Ping tests ----------

func TestStreamScannerHandler_PingSentDuringSlowUpstream(t *testing.T) {
	setting := operation_setting.GetGeneralSetting()
	oldEnabled := setting.PingIntervalEnabled
	oldSeconds := setting.PingIntervalSeconds
	setting.PingIntervalEnabled = true
	setting.PingIntervalSeconds = 1
	t.Cleanup(func() {
		setting.PingIntervalEnabled = oldEnabled
		setting.PingIntervalSeconds = oldSeconds
	})

	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		for i := range 4 {
			fmt.Fprintf(pw, "data: chunk_%d\n", i)
			time.Sleep(400 * time.Millisecond)
		}
		fmt.Fprint(pw, "data: [DONE]\n")
	}()

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	resp := &http.Response{Body: pr}
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{}}

	var count atomic.Int64
	done := make(chan struct{})
	go func() {
		StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {
			count.Add(1)
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stream to finish")
	}

	assert.Equal(t, int64(4), count.Load())

	body := recorder.Body.String()
	pingCount := strings.Count(body, ": PING")
	assert.GreaterOrEqual(t, pingCount, 1,
		"expected at least 1 ping during slow stream with 1s interval; got %d", pingCount)
}

func TestStreamScannerHandler_PingDisabledByRelayInfo(t *testing.T) {
	setting := operation_setting.GetGeneralSetting()
	oldEnabled := setting.PingIntervalEnabled
	oldSeconds := setting.PingIntervalSeconds
	setting.PingIntervalEnabled = true
	setting.PingIntervalSeconds = 1
	t.Cleanup(func() {
		setting.PingIntervalEnabled = oldEnabled
		setting.PingIntervalSeconds = oldSeconds
	})

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	resp := &http.Response{Body: io.NopCloser(strings.NewReader(buildSSEBody(5)))}
	info := &relaycommon.RelayInfo{
		DisablePing: true,
		ChannelMeta: &relaycommon.ChannelMeta{},
	}

	var count atomic.Int64
	done := make(chan struct{})
	go func() {
		StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {
			count.Add(1)
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out")
	}

	assert.Equal(t, int64(5), count.Load())

	body := recorder.Body.String()
	pingCount := strings.Count(body, ": PING")
	assert.Equal(t, 0, pingCount, "pings should be disabled when DisablePing=true")
}

// ---------- StreamStatus integration ----------

func TestStreamScannerHandler_StreamStatus_DoneReason(t *testing.T) {
	t.Parallel()

	body := buildSSEBody(10)
	c, resp, info := setupStreamTest(t, strings.NewReader(body))

	StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {})

	require.NotNil(t, info.StreamStatus)
	assert.Equal(t, relaycommon.StreamEndReasonDone, info.StreamStatus.EndReason)
	assert.Nil(t, info.StreamStatus.EndError)
	assert.True(t, info.StreamStatus.IsNormalEnd())
	assert.False(t, info.StreamStatus.HasErrors())
}

func TestStreamScannerHandler_StreamStatus_EOFWithoutDone(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	for i := range 5 {
		fmt.Fprintf(&b, "data: {\"id\":%d}\n", i)
	}
	c, resp, info := setupStreamTest(t, strings.NewReader(b.String()))

	StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {})

	require.NotNil(t, info.StreamStatus)
	assert.Equal(t, relaycommon.StreamEndReasonEOF, info.StreamStatus.EndReason)
	assert.True(t, info.StreamStatus.IsNormalEnd())
}

func TestStreamScannerHandler_StreamStatus_HandlerStop(t *testing.T) {
	t.Parallel()

	body := buildSSEBody(100)
	c, resp, info := setupStreamTest(t, strings.NewReader(body))

	var count atomic.Int64
	StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {
		n := count.Add(1)
		if n >= 10 {
			sr.Stop(fmt.Errorf("stop at 10"))
		}
	})

	require.NotNil(t, info.StreamStatus)
	assert.Equal(t, relaycommon.StreamEndReasonHandlerStop, info.StreamStatus.EndReason)
	assert.True(t, info.StreamStatus.HasErrors())
}

func TestStreamScannerHandler_StreamStatus_HandlerDone(t *testing.T) {
	t.Parallel()

	body := buildSSEBody(20)
	c, resp, info := setupStreamTest(t, strings.NewReader(body))

	var count atomic.Int64
	StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {
		n := count.Add(1)
		if n >= 5 {
			sr.Done()
		}
	})

	assert.Equal(t, int64(5), count.Load())
	require.NotNil(t, info.StreamStatus)
	assert.Equal(t, relaycommon.StreamEndReasonDone, info.StreamStatus.EndReason)
	assert.False(t, info.StreamStatus.HasErrors())
}

func TestStreamScannerHandler_StreamStatus_Timeout(t *testing.T) {
	// Not parallel: modifies global constant.StreamingTimeout
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 1
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	pr, pw := io.Pipe()
	go func() {
		fmt.Fprint(pw, "data: {\"id\":1}\n")
		time.Sleep(2 * time.Second)
		pw.Close()
	}()

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	resp := &http.Response{Body: pr}
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{}}

	done := make(chan struct{})
	go func() {
		StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stream timeout")
	}

	require.NotNil(t, info.StreamStatus)
	assert.Equal(t, relaycommon.StreamEndReasonTimeout, info.StreamStatus.EndReason)
	assert.False(t, info.StreamStatus.IsNormalEnd())
}

func TestStreamScannerHandler_StreamStatus_SoftErrors(t *testing.T) {
	t.Parallel()

	body := buildSSEBody(10)
	c, resp, info := setupStreamTest(t, strings.NewReader(body))

	StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {
		sr.Error(fmt.Errorf("soft error for chunk"))
	})

	require.NotNil(t, info.StreamStatus)
	assert.Equal(t, relaycommon.StreamEndReasonDone, info.StreamStatus.EndReason)
	assert.True(t, info.StreamStatus.HasErrors())
	assert.Equal(t, 10, info.StreamStatus.TotalErrorCount())
}

func TestStreamScannerHandler_StreamStatus_MultipleErrorsPerChunk(t *testing.T) {
	t.Parallel()

	body := buildSSEBody(5)
	c, resp, info := setupStreamTest(t, strings.NewReader(body))

	StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {
		sr.Error(fmt.Errorf("error A"))
		sr.Error(fmt.Errorf("error B"))
	})

	require.NotNil(t, info.StreamStatus)
	assert.Equal(t, relaycommon.StreamEndReasonDone, info.StreamStatus.EndReason)
	assert.Equal(t, 10, info.StreamStatus.TotalErrorCount())
}

func TestStreamScannerHandler_StreamStatus_ErrorThenStop(t *testing.T) {
	t.Parallel()

	// Use a large body without [DONE] to avoid race between scanner's [DONE]
	// and handler's Stop on the sync.Once EndReason.
	var b strings.Builder
	for i := range 100 {
		fmt.Fprintf(&b, "data: {\"id\":%d}\n", i)
	}
	c, resp, info := setupStreamTest(t, strings.NewReader(b.String()))

	var count atomic.Int64
	StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {
		count.Add(1)
		sr.Error(fmt.Errorf("soft error"))
		sr.Stop(fmt.Errorf("fatal"))
	})

	assert.Equal(t, int64(1), count.Load())
	require.NotNil(t, info.StreamStatus)
	assert.Equal(t, relaycommon.StreamEndReasonHandlerStop, info.StreamStatus.EndReason)
	assert.Equal(t, 2, info.StreamStatus.TotalErrorCount())
}

func TestStreamScannerHandler_StreamStatus_InitializedIfNil(t *testing.T) {
	t.Parallel()

	body := buildSSEBody(1)
	c, resp, info := setupStreamTest(t, strings.NewReader(body))

	assert.Nil(t, info.StreamStatus)

	StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {})

	assert.NotNil(t, info.StreamStatus)
}

func TestStreamScannerHandler_StreamStatus_ReplacesPreInitialized(t *testing.T) {
	t.Parallel()

	body := buildSSEBody(5)
	c, resp, info := setupStreamTest(t, strings.NewReader(body))

	info.StreamStatus = relaycommon.NewStreamStatus()
	info.StreamStatus.RecordError("pre-existing error")

	StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {})

	assert.Equal(t, relaycommon.StreamEndReasonDone, info.StreamStatus.EndReason)
	assert.Equal(t, 0, info.StreamStatus.TotalErrorCount())
}

// A stream without a single data event is recorded with what the upstream
// sent instead; the event count is cumulative across retry attempts.
func TestStreamScannerHandler_EndedWithoutEvent(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name     string
		body     string
		received int
		want     bool
		wantText string
	}{
		{name: "JSON error body", body: "{\"error\":{\"message\":\"overloaded\"}}\n", want: true, wantText: `{"error":{"message":"overloaded"}}`},
		{name: "SSE fields and DONE only", body: ": keepalive\nevent: ping\nid: 1\nretry: 10\n\ndata: [DONE]\n", want: true},
		{name: "empty body on a retry", received: 3, want: true},
		{name: "one data event", body: "data: {\"x\":1}\nnot an event\n", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			for _, parser := range []struct {
				name    string
				options []StreamScannerOption
			}{
				{name: "default scanner"},
				{name: "with disconnect drain", options: []StreamScannerOption{WithClientDisconnectDrain()}},
			} {
				t.Run(parser.name, func(t *testing.T) {
					c, resp, info := setupStreamTest(t, strings.NewReader(test.body))
					info.ReceivedResponseCount = test.received
					StreamScannerHandler(c, resp, info, func(string, *StreamResult) {}, parser.options...)
					assert.Equal(t, test.want, info.StreamStatus.EndedWithoutEvent())
					assert.Equal(t, test.wantText, info.StreamStatus.NonEventText())
				})
			}
		})
	}
}

// A client that leaves first does not make an empty stream, because the
// upstream may still have been working on the request.
func TestStreamScannerHandler_ClientGoneIsNotEndedWithoutEvent(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	t.Cleanup(func() {
		_ = pr.Close()
		_ = pw.Close()
	})
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	info := &relaycommon.RelayInfo{DisablePing: true, ChannelMeta: &relaycommon.ChannelMeta{}}
	cancel()

	StreamScannerHandler(c, &http.Response{Body: pr}, info, func(data string, sr *StreamResult) {})

	assert.Equal(t, relaycommon.StreamEndReasonClientGone, info.StreamStatus.EndReason)
	assert.False(t, info.StreamStatus.EndedWithoutEvent())
}

func TestNewStreamScannerCallerLimit(t *testing.T) {
	// The smaller buffer must actually constrain a line; a preallocated 64 KiB
	// buffer would otherwise bypass this caller's 1 KiB limit in bufio.Scanner.
	scanner := NewStreamScanner(strings.NewReader(strings.Repeat("x", 2048)+"\n"), 1024)
	assert.False(t, scanner.Scan())
	require.Error(t, scanner.Err())
	scanner = NewStreamScanner(strings.NewReader("data: ok\n"), 1024)
	require.True(t, scanner.Scan())
	assert.Equal(t, "data: ok", scanner.Text())
	require.NoError(t, scanner.Err())
}

func TestStreamScannerHandler_PreservesUpstreamErrorAfterClientCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
	c, resp, info := setupStreamTest(t, pr)
	c.Request = c.Request.WithContext(ctx)
	resp.Body = pr
	info.IsStream = true
	info.DisablePing = true
	const message = "Selected model is at capacity. Please try a different model."
	captured := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		StreamScannerHandler(c, resp, info, func(data string, sr *StreamResult) {
			captured <- info.StreamStatus.UpstreamErrorMessage()
			cancel()
		})
		close(done)
	}()
	_, err := fmt.Fprintln(pw, `data: {"type":"error","error":{"code":"server_is_overloaded","type":"overloaded_error","param":"model","message":"`+message+`"}}`)
	require.NoError(t, err)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not finish after cancellation")
	}
	assert.Equal(t, message, <-captured, "capture must happen before downstream handling")
	assert.Equal(t, relaycommon.StreamEndReasonClientGone, info.StreamStatus.EndReason)
	assert.ErrorIs(t, info.StreamStatus.EndError, context.Canceled)
	info.StreamStatus.CaptureUpstreamError(`{"type":"error","message":"context canceled"}`)
	other := service.GenerateTextOtherInfo(c, info, 1, 1, 1, 0, 1, 0, 1).Snapshot()
	stream, ok := other["stream_status"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "error", stream["status"])
	assert.Equal(t, "client_gone", stream["end_reason"])
	assert.Equal(t, "context canceled", stream["end_error"])
	assert.Equal(t, message, stream["upstream_error"])
	assert.Equal(t, &relaycommon.UpstreamErrorDetails{
		Code: "server_is_overloaded", Type: "overloaded_error", Param: "model", Message: message,
	}, stream["upstream_error_details"])
	assert.NotContains(t, other, "upstream_error")
	errorOther := model.NewLogOther()
	service.AppendRelayErrorLogAdminInfo(c, info, errorOther)
	assert.Equal(t, stream, errorOther.Snapshot()["stream_status"])
}

func TestStreamScannerHandler_CodeOnlyErrorReachesLog(t *testing.T) {
	c, resp, info := setupStreamTest(t, strings.NewReader("event: error\ndata: {\"code\":\"future_provider_error\"}\n\n"))
	info.IsStream = true
	StreamScannerHandler(c, resp, info, func(string, *StreamResult) {})
	other := model.NewLogOther()
	service.AppendRelayErrorLogAdminInfo(c, info, other)
	stream, ok := other.Snapshot()["stream_status"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "error", stream["status"])
	assert.Equal(t, "eof", stream["end_reason"])
	assert.Equal(t, &relaycommon.UpstreamErrorDetails{Code: "future_provider_error"}, stream["upstream_error_details"])
	assert.NotContains(t, stream, "upstream_error", "do not invent a message")
}

func TestStreamScannerHandler_UpstreamErrorEnvelopes(t *testing.T) {
	for _, tc := range []struct{ name, event, message string }{
		{"response.error flat", `{"type":"response.error","message":"at capacity"}`, "at capacity"},
		{"response.error nested", `{"type":"response.error","response":{"error":{"message":"at capacity"}}}`, "at capacity"},
		{"responses flat", `{"type":"error","message":"at capacity"}`, "at capacity"},
		{"claude error", `{"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`, "overloaded"},
		{"responses failed", `{"type":"response.failed","response":{"error":{"message":"server overloaded"}}}`, "server overloaded"},
		{"responses done failed", `{"type":"response.done","response":{"status":"failed","error":{"message":"server overloaded"}}}`, "server overloaded"},
		{"bare error", `{"error":{"message":"upstream unavailable"}}`, "upstream unavailable"},
		{"string error", `{"error":"upstream unavailable"}`, "upstream unavailable"},
		{"content is not an error", `{"type":"response.output_text.delta","delta":"Selected model is at capacity"}`, ""},
		{"nested content is not an error", `{"choices":[{"delta":{"content":"overloaded","error":{"message":"fictional"}}}]}`, ""},
		{"echoed channel key", `{"error":{"message":"Incorrect API key provided: channel-secret"}}`, "Incorrect API key provided: ***"},
		{"malformed", `{"type":"error","message":"incomplete"`, ""},
		{"bounded unicode", `{"error":{"message":"` + strings.Repeat("慢", 2100) + `"}}`, strings.Repeat("慢", 2048) + "…"},
		{"masked and normalized", `{"error":{"message":" api_key:secret\nretry\u0000later "}}`, "api_key:*** retry later"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, resp, info := setupStreamTest(t, strings.NewReader("data: "+tc.event+"\ndata: [DONE]\n"))
			info.IsStream = true
			info.ApiKey = "channel-secret"
			info.BeginAttempt()
			StreamScannerHandler(c, resp, info, func(string, *StreamResult) {})
			assert.Equal(t, tc.message, info.StreamStatus.UpstreamErrorMessage())
			other := service.GenerateTextOtherInfo(c, info, 1, 1, 1, 0, 1, 0, 1).Snapshot()
			stream := other["stream_status"].(map[string]any)
			if tc.message == "" {
				assert.False(t, info.FirstResponseTime.IsZero(), "ordinary data must record first response time")
				assert.Equal(t, "ok", stream["status"])
				assert.True(t, service.RequestPolicy(c).Successful)
				assert.NotContains(t, stream, "upstream_error")
			} else {
				assert.True(t, info.FirstResponseTime.IsZero(), "an upstream error must not record first response time")
				assert.Equal(t, "error", stream["status"])
				assert.Equal(t, "done", stream["end_reason"])
				assert.False(t, service.RequestPolicy(c).Successful)
			}
		})
	}
}

// Cancel from the read boundary, after bytes arrive but before Scan returns.
type cancelOnRead struct {
	io.Reader
	cancel context.CancelFunc
	reads  int
	closed atomic.Bool
}

func (r *cancelOnRead) Read(p []byte) (int, error) {
	r.reads++
	n, err := r.Reader.Read(p)
	r.cancel()
	return n, err
}

func (r *cancelOnRead) Close() error {
	r.closed.Store(true)
	return nil
}

func TestStreamScannerHandler_PreservesAlreadyReadErrorOnCancel(t *testing.T) {
	for _, tc := range []struct {
		name    string
		buffer  string
		unread  string
		message string
	}{
		{"typed error", "data: {\"type\":\"response.error\",\"message\":\"at capacity\"}\n", "", "at capacity"},
		{"named error", "event: error\ndata: {\"message\":\"at capacity\"}\n\n", "", "at capacity"},
		{"CRLF named error", "event: response.error\r\ndata: {\"message\":\"overloaded\"}\r\n\r\n", "", "overloaded"},
		{"multiline error", "event: error\ndata: {\ndata: \"message\":\"overloaded\"}\n\n", "", "overloaded"},
		{"content before error", "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\nevent: error\ndata: {\"message\":\"overloaded\"}\n\n", "", "overloaded"},
		{"event type reset", "event: error\n\ndata: {\"message\":\"ordinary content\"}\n\n", "", ""},
		{"error not yet received", "event: error\n", "data: {\"message\":\"not received\"}\n\n", ""},
		{"unfinished line", "event: error\ndata: {\"message\":\"unfinished\"}", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			body := &cancelOnRead{
				Reader: io.MultiReader(strings.NewReader(tc.buffer), strings.NewReader(tc.unread)),
				cancel: cancel,
			}
			c, resp, info := setupStreamTest(t, body)
			resp.Body = body
			c.Request = c.Request.WithContext(ctx)
			info.DisablePing = true
			var forwarded atomic.Int64
			StreamScannerHandler(c, resp, info, func(string, *StreamResult) { forwarded.Add(1) })
			assert.Equal(t, tc.message, info.StreamStatus.UpstreamErrorMessage())
			assert.Equal(t, relaycommon.StreamEndReasonClientGone, info.StreamStatus.EndReason)
			assert.ErrorIs(t, info.StreamStatus.EndError, context.Canceled)
			assert.Zero(t, forwarded.Load(), "must not forward after cancellation")
			assert.Equal(t, 1, body.reads, "must not read upstream again after cancellation")
			assert.True(t, body.closed.Load(), "must close upstream on cancellation")
		})
	}
}

func TestStreamDrainTimeoutConfiguration(t *testing.T) {
	previousStreamingTimeout, previousDrainTimeout := constant.StreamingTimeout, constant.StreamDrainTimeout
	t.Cleanup(func() {
		constant.StreamingTimeout, constant.StreamDrainTimeout = previousStreamingTimeout, previousDrainTimeout
	})

	constant.StreamingTimeout, constant.StreamDrainTimeout = 4, 9
	assert.Equal(t, 4*time.Second, StreamDrainTimeout(), "the streaming timeout caps the response-header wait")
	constant.StreamDrainTimeout = 2
	assert.Equal(t, 2*time.Second, StreamDrainTimeout())
	constant.StreamDrainTimeout = 0
	assert.Zero(t, StreamDrainTimeout(), "zero disables post-disconnect collection")
}

func TestStreamDrainTimeoutZeroCancelsUpstreamImmediately(t *testing.T) {
	previousStreamingTimeout, previousDrainTimeout := constant.StreamingTimeout, constant.StreamDrainTimeout
	constant.StreamingTimeout, constant.StreamDrainTimeout = 10, 0
	t.Cleanup(func() {
		constant.StreamingTimeout, constant.StreamDrainTimeout = previousStreamingTimeout, previousDrainTimeout
	})

	client, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	upstream, release := NewStreamUpstreamContext(client, client, client)
	defer release()
	cancelClient()
	select {
	case <-upstream.Done():
		assert.ErrorIs(t, context.Cause(upstream), context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("zero drain timeout did not cancel the upstream request")
	}
}

func TestStreamScannerDispatchesCompleteSSEFramesWithEventType(t *testing.T) {
	sse := "event: response.failed\n" +
		"data: {\"response\":{\n" +
		"data: \"status\":\"failed\",\"usage\":{\"input_tokens\":2,\"output_tokens\":1,\"total_tokens\":3}}}\n\n"
	for _, disconnected := range []bool{false, true} {
		t.Run(map[bool]string{false: "connected", true: "after_disconnect"}[disconnected], func(t *testing.T) {
			contextValue, cancel := context.WithCancel(context.Background())
			defer cancel()
			c, resp, info := setupStreamTest(t, strings.NewReader(sse))
			c.Request = c.Request.WithContext(contextValue)
			common.SetContextKey(c, constant.ContextKeyRelayClientContext, contextValue)
			if disconnected {
				cancel()
			}

			var received []string
			var eventTypes []string
			StreamScannerHandler(c, resp, info, func(data string, result *StreamResult) {
				received = append(received, data)
				eventTypes = append(eventTypes, result.EventType())
			}, WithClientDisconnectDrain())

			require.Len(t, received, 1)
			assert.Contains(t, received[0], "\n\"status\":\"failed\"")
			assert.Equal(t, []string{"response.failed"}, eventTypes)
		})
	}
}

func TestStreamScannerClassifiesAttemptCancellationSeparately(t *testing.T) {
	clientContext, cancelClient := context.WithCancel(context.Background())
	defer cancelClient()
	attemptContext, cancelAttempt := context.WithCancel(clientContext)
	body := &cancelOnRead{Reader: strings.NewReader("data: {\"type\":\"response.created\"}\n\n"), cancel: cancelAttempt}
	c, resp, info := setupStreamTest(t, body)
	resp.Body = body
	c.Request = c.Request.WithContext(attemptContext)
	common.SetContextKey(c, constant.ContextKeyRelayClientContext, clientContext)
	info.DisablePing = true

	var received atomic.Int64
	StreamScannerHandler(c, resp, info, func(string, *StreamResult) { received.Add(1) }, WithClientDisconnectDrain())

	assert.NoError(t, clientContext.Err())
	assert.Equal(t, relaycommon.StreamEndReasonHandlerStop, info.StreamStatus.EndReason)
	assert.Zero(t, received.Load(), "a canceled attempt must not be mistaken for a client disconnect and drained")
}

func TestStreamScannerHandlerNamedErrorsReachLog(t *testing.T) {
	for _, tc := range []struct{ name, body, message string }{
		{"named error", "event: error\ndata: {\"message\":\"at capacity\"}\n\n", "at capacity"},
		{"named response error", "event: response.error\ndata: {\"message\":\"overloaded\"}\n\n", "overloaded"},
		{"multiline named error", "event: error\ndata: {\ndata: \"message\":\"overloaded\"}\n\n", "overloaded"},
		{"nested untyped error", "data: {\"response\":{\"error\":{\"message\":\"overloaded\"}}}\n\n", "overloaded"},
		{"event reset", "event: error\n\ndata: {\"message\":\"ordinary content\"}\n\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, resp, info := setupStreamTest(t, strings.NewReader(tc.body+"data: [DONE]\n"))
			info.IsStream = true
			StreamScannerHandler(c, resp, info, func(string, *StreamResult) {})
			other := model.NewLogOther()
			service.AppendRelayErrorLogAdminInfo(c, info, other)
			stream, ok := other.Snapshot()["stream_status"].(map[string]any)
			require.True(t, ok)
			if tc.message == "" {
				assert.NotContains(t, stream, "upstream_error")
			} else {
				assert.Equal(t, tc.message, stream["upstream_error"])
			}
		})
	}
}

// ---------- Write deadlines ----------

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (r *deadlineRecorder) SetWriteDeadline(deadline time.Time) error {
	r.deadlines = append(r.deadlines, deadline)
	return nil
}

func TestStreamWriteBudget(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	var budget StreamWriteBudget
	steps := []struct {
		name  string
		at    time.Duration
		bytes int
		want  time.Duration
	}{
		{"small event", 0, 8 << 10, 31 * time.Second},
		{"image event gets the time a slow client needs", 0, 3600 << 10, 481 * time.Second},
		{"next write keeps the image budget", 60 * time.Second, 8 << 10, 482 * time.Second},
		{"budget starts over once it ran out", 600 * time.Second, 8 << 10, 631 * time.Second},
	}
	for _, step := range steps {
		assert.Equal(t, start.Add(step.want), budget.Deadline(start.Add(step.at), step.bytes), step.name)
	}
}

func TestSetEventStreamHeadersBoundsStreamWritesByBudget(t *testing.T) {
	recorder := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
	SetEventStreamHeaders(c)

	before := time.Now()
	require.NoError(t, StringData(c, strings.Repeat("A", 3600<<10)))

	require.NotEmpty(t, recorder.deadlines)
	assert.False(t, recorder.deadlines[0].Before(before.Add(streamWriteTimeout+450*time.Second)))
	assert.Contains(t, recorder.Body.String(), "data: AAAA")
}

func TestStreamScannerHandler_WithFirstResponsePredicate(t *testing.T) {
	t.Parallel()

	newPendingInfo := func(t *testing.T, c *gin.Context) *relaycommon.RelayInfo {
		t.Helper()
		stream := true
		info, err := relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, &dto.GeneralOpenAIRequest{Model: "gpt-4o", Stream: &stream}, nil)
		require.NoError(t, err)
		return info
	}

	t.Run("delays first response until predicate matches and stops evaluating after latch", func(t *testing.T) {
		t.Parallel()
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			_, _ = fmt.Fprint(pw, "data: empty-1\n\n")
			time.Sleep(80 * time.Millisecond)
			_, _ = fmt.Fprint(pw, "data: token-1\n\n")
			_, _ = fmt.Fprint(pw, "data: token-2\n\n")
			_, _ = fmt.Fprint(pw, "data: [DONE]\n\n")
		}()

		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := newPendingInfo(t, c)
		resp := &http.Response{Body: pr}

		var predCalls atomic.Int64
		var received []string
		StreamScannerHandler(c, resp, info, func(data string, _ *StreamResult) {
			received = append(received, data)
		}, WithFirstResponsePredicate(func(data string) bool {
			predCalls.Add(1)
			return strings.HasPrefix(data, "token-")
		}))

		assert.Equal(t, []string{"empty-1", "token-1", "token-2"}, received)
		assert.Equal(t, int64(2), predCalls.Load(), "predicate should not be called after latching")
		assert.True(t, info.HasSendResponse())
		assert.GreaterOrEqual(t, info.FirstResponseTime.Sub(info.StartTime), 70*time.Millisecond)
	})

	t.Run("leaves first response unset when no chunk matches", func(t *testing.T) {
		t.Parallel()
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := newPendingInfo(t, c)
		resp := &http.Response{Body: io.NopCloser(strings.NewReader("data: empty-1\n\ndata: empty-2\n\ndata: [DONE]\n\n"))}

		StreamScannerHandler(c, resp, info, func(string, *StreamResult) {}, WithFirstResponsePredicate(func(string) bool {
			return false
		}))

		assert.False(t, info.HasSendResponse())
		assert.True(t, info.IsFirstResponsePending())
		assert.Equal(t, 2, info.ReceivedResponseCount)
	})
}
