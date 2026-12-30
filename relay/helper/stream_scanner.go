package helper

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/bytedance/gopkg/util/gopool"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const (
	InitialScannerBufferSize    = 64 << 10  // 64KB (64*1024)
	DefaultMaxScannerBufferSize = 128 << 20 // 64MB (64*1024*1024) default SSE buffer size
	DefaultPingInterval         = 10 * time.Second
	// streamWriteTimeout bounds a write blocked on a client that stopped
	// reading so the unconditional wg.Wait() in cleanup can always finish.
	// Without it, a connected client with a full TCP buffer (no server
	// WriteTimeout) could hang the handler forever. StreamWriteBudget adds the
	// time a client reading at streamMinClientRate needs for the data.
	streamWriteTimeout  = 30 * time.Second
	streamMinClientRate = 8 << 10 // bytes per second
	maxNonEventText     = 2 << 10
)

func getScannerBufferSize() int {
	if constant.StreamScannerMaxBufferMB > 0 {
		return constant.StreamScannerMaxBufferMB << 20
	}
	return DefaultMaxScannerBufferSize
}

// NewStreamScanner shares relay scanner configuration. Callers buffering bounded
// task state may additionally cap a line without increasing the configured limit.
func NewStreamScanner(reader io.Reader, maxBytes ...int) *bufio.Scanner {
	limit := getScannerBufferSize()
	if len(maxBytes) > 0 && maxBytes[0] > 0 {
		limit = min(limit, maxBytes[0])
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, min(InitialScannerBufferSize, limit)), limit)
	return scanner
}

type clientCancelReader struct {
	io.Reader
	ctx context.Context
}

func (r *clientCancelReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

// TrackGenerationStream supplies terminal tracking for adaptors that own
// their scanner (e.g. NDJSON). They mark protocol success/failure themselves.
// Do not synthesize SSE no-event errors here: these transports keep their
// original response and retry behavior even when the upstream ends early.
func TrackGenerationStream(c *gin.Context, info *relaycommon.RelayInfo, scanner *bufio.Scanner) func() {
	status := relaycommon.NewStreamStatus()
	status.RequireTerminal()
	info.StreamStatus = status
	return func() {
		if info.Generation.DownstreamStopped || c.Request != nil && c.Request.Context().Err() != nil {
			status.SetEndReason(relaycommon.StreamEndReasonClientGone, nil)
		} else if err := scanner.Err(); err != nil {
			status.SetEndReason(relaycommon.StreamEndReasonScannerErr, err)
		} else {
			status.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
		}
	}
}

func copyCodexSSEHeaders(c *gin.Context, resp *http.Response) {
	if c == nil || c.Writer == nil || resp == nil {
		return
	}
	// codex
	for _, name := range []string{"X-Reasoning-Included", "X-Codex-Turn-State"} {
		values := resp.Header.Values(name)
		if !service.ShouldCopyUpstreamHeader(c, name, values) {
			continue
		}
		for _, value := range values {
			if value != "" {
				c.Writer.Header().Add(name, value)
			}
		}
	}
}

// StreamWriteBudget gives the writes of one stream a deadline of
// streamWriteTimeout past the time a client reading at streamMinClientRate
// needs for everything written so far. A fixed deadline per write cut slow
// clients off in the middle of a multi-megabyte image event, and the timeout
// looked like a client disconnect. The budget carries over between writes
// because the kernel can still hold megabytes of earlier writes and wakes a
// blocked writer only after a large part of them drains. A client that stops
// reading is still cut off once the budget runs out. Callers serialize writes.
type StreamWriteBudget struct {
	drainBy time.Time
}

// Deadline returns the write deadline for n more bytes written at now.
func (b *StreamWriteBudget) Deadline(now time.Time, n int) time.Time {
	if b.drainBy.Before(now) {
		b.drainBy = now
	}
	b.drainBy = b.drainBy.Add(time.Duration(n) * time.Second / streamMinClientRate)
	return b.drainBy.Add(streamWriteTimeout)
}

// streamResponseWriter sets the connection write deadline from its budget
// before every write. Writers that don't support deadlines (e.g. httptest
// recorders) are silently ignored.
type streamResponseWriter struct {
	gin.ResponseWriter
	budget StreamWriteBudget
}

func (w *streamResponseWriter) Write(p []byte) (int, error) {
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(w.budget.Deadline(time.Now(), len(p)))
	return w.ResponseWriter.Write(p)
}

func (w *streamResponseWriter) WriteString(s string) (int, error) {
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(w.budget.Deadline(time.Now(), len(s)))
	return w.ResponseWriter.WriteString(s)
}

// Unwrap lets http.ResponseController reach the connection.
func (w *streamResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// StreamScannerOption customizes StreamScannerHandler behavior.
type StreamScannerOption func(*streamScannerConfig)

type streamScannerConfig struct {
	isFirstResponse      func(data string) bool
	drainAfterDisconnect bool
}

// WithClientDisconnectDrain collects terminal usage from the current upstream
// after connection cancellation. Handlers must skip downstream writes then.
func WithClientDisconnectDrain() StreamScannerOption {
	return func(cfg *streamScannerConfig) { cfg.drainAfterDisconnect = true }
}

// WithFirstResponsePredicate delays info.SetFirstResponseTime until a
// non-[DONE] SSE data frame satisfies pred. A nil predicate preserves the
// default behavior of recording the first non-[DONE] data frame.
func WithFirstResponsePredicate(pred func(data string) bool) StreamScannerOption {
	return func(cfg *streamScannerConfig) {
		cfg.isFirstResponse = pred
	}
}

func StreamScannerHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo, dataHandler func(data string, sr *StreamResult), opts ...StreamScannerOption) {

	if resp == nil || dataHandler == nil {
		return
	}

	var cfg streamScannerConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	// Finish the request keepalive before changing headers. The scanner owns
	// subsequent ping and data writes through its shared write mutex.
	if writer := keepAliveWriter(c); writer != nil {
		writer.stop()
	}

	// 无条件新建 StreamStatus
	info.StreamStatus = relaycommon.NewStreamStatus()
	receivedBefore := info.ReceivedResponseCount
	var nonEventText strings.Builder
	requestContext := c.Request.Context()
	clientContext := RelayClientContext(c)
	canDrain := func() bool {
		return cfg.drainAfterDisconnect && clientContext.Err() != nil && StreamDrainTimeout() > 0
	}
	setRequestEndReason := func(err error) {
		if clientErr := clientContext.Err(); clientErr != nil {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, clientErr)
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonTimeout, err)
			return
		}
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonHandlerStop, err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	streamingTimeout := time.Duration(constant.StreamingTimeout) * time.Second

	var (
		stopChan    = make(chan bool, 3) // 增加缓冲区避免阻塞
		ticker      = time.NewTicker(streamingTimeout)
		pingTicker  *time.Ticker
		writeMutex  sync.Mutex     // Mutex to protect concurrent writes
		wg          sync.WaitGroup // 用于等待所有 goroutine 退出
		cleanupOnce sync.Once
		stopOnce    sync.Once
	)
	var reader io.Reader = resp.Body
	if !cfg.drainAfterDisconnect {
		reader = &clientCancelReader{Reader: resp.Body, ctx: requestContext}
	}
	scanner := NewStreamScanner(reader)

	stop := func() {
		stopOnce.Do(func() {
			close(stopChan)
		})
	}

	upstreamKey := ""
	if info.ChannelMeta != nil {
		upstreamKey = info.ApiKey
	}
	generalSettings := operation_setting.GetGeneralSetting()
	pingEnabled := generalSettings.PingIntervalEnabled && !info.DisablePing
	pingInterval := time.Duration(generalSettings.PingIntervalSeconds) * time.Second
	if pingInterval <= 0 {
		pingInterval = DefaultPingInterval
	}

	if pingEnabled {
		pingTicker = time.NewTicker(pingInterval)
	}

	logger.LogDebug(c, "relay timeout seconds: %d", common.RelayTimeout)
	logger.LogDebug(c, "relay max idle conns: %d", common.RelayMaxIdleConns)
	logger.LogDebug(c, "relay max idle conns per host: %d", common.RelayMaxIdleConnsPerHost)
	logger.LogDebug(c, "streaming timeout seconds: %d", int64(streamingTimeout.Seconds()))
	logger.LogDebug(c, "ping interval seconds: %d", int64(pingInterval.Seconds()))

	cleanup := func() {
		cleanupOnce.Do(func() {
			cancel()
			stop()
			if resp.Body != nil {
				_ = resp.Body.Close()
			}

			ticker.Stop()
			if pingTicker != nil {
				pingTicker.Stop()
			}

			wg.Wait()
		})
	}
	// Ensure gin.Context is not returned to Gin's pool while any stream goroutine can still use it.
	defer cleanup()

	scanner.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		// A canceled read is not an upstream EOF: discard an unfinished line.
		if atEOF && requestContext.Err() != nil && !canDrain() && bytes.IndexByte(data, '\n') < 0 {
			return len(data), nil, nil
		}
		return bufio.ScanLines(data, atEOF)
	})
	copyCodexSSEHeaders(c, resp)
	SetEventStreamHeaders(c)

	ctx = context.WithValue(ctx, "stop_chan", stopChan)

	// Handle ping data sending with improved error handling
	if pingEnabled && pingTicker != nil {
		wg.Add(1)
		gopool.Go(func() {
			defer func() {
				if r := recover(); r != nil {
					logger.LogError(c, common.LogText("ping goroutine panic: %v", r))
					info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonPanic, fmt.Errorf("ping panic: %v", r))
					stop()
				}
				logger.LogDebug(c, "ping goroutine exited")
				wg.Done()
			}()

			// 添加超时保护，防止 goroutine 无限运行
			maxPingDuration := 30 * time.Minute // 最大 ping 持续时间
			pingTimeout := time.NewTimer(maxPingDuration)
			defer pingTimeout.Stop()

			for {
				select {
				case <-pingTicker.C:
					var err error
					func() {
						writeMutex.Lock()
						defer writeMutex.Unlock()
						err = PingData(c)
					}()
					if err != nil {
						logger.LogError(c, common.LogText("ping data error: %s", err.Error()))
						info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonPingFail, err)
						return
					}
					logger.LogDebug(c, "ping data sent")
				case <-ctx.Done():
					return
				case <-stopChan:
					return
				case <-c.Request.Context().Done():
					// 监听客户端断开连接
					return
				case <-pingTimeout.C:
					logger.LogError(c, common.LogText("ping goroutine max duration reached"))
					return
				}
			}
		})
	}

	type streamFrame struct {
		data      string
		eventType string
	}
	dataChan := make(chan streamFrame, 10)
	sr := newStreamResult(info.StreamStatus)
	sr.client = clientContext
	sr.request = requestContext

	wg.Add(1)
	gopool.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				logger.LogError(c, common.LogText("data handler goroutine panic: %v", r))
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonPanic, fmt.Errorf("handler panic: %v", r))
			}
			stop()
			wg.Done()
		}()
		for frame := range dataChan {
			if err := requestContext.Err(); err != nil {
				setRequestEndReason(err)
				if !canDrain() {
					return
				}
			}
			sr.reset()
			func() {
				writeMutex.Lock()
				defer writeMutex.Unlock()
				if requestContext.Err() != nil && !canDrain() {
					return
				}
				sr.draining = clientContext.Err() != nil
				sr.eventType = frame.eventType
				dataHandler(frame.data, sr)
			}()
			if sr.IsStopped() {
				return
			}
		}
	})

	// Scanner goroutine with improved error handling
	wg.Add(1)
	common.RelayCtxGo(ctx, func() {
		defer func() {
			close(dataChan)
			if r := recover(); r != nil {
				logger.LogError(c, common.LogText("scanner goroutine panic: %v", r))
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonPanic, fmt.Errorf("scanner panic: %v", r))
			}
			stop()
			logger.LogDebug(c, "scanner goroutine exited")
			wg.Done()
		}()

		captureNonEventText := func(line string) {
			if info.ReceivedResponseCount != receivedBefore || nonEventText.Len() >= maxNonEventText {
				return
			}
			line = strings.TrimSpace(line)
			field, _, _ := strings.Cut(line, ":")
			switch field {
			case "", "event", "id", "retry":
				return
			}
			if nonEventText.Len() > 0 {
				nonEventText.WriteByte('\n')
			}
			nonEventText.WriteString(line[:min(len(line), maxNonEventText-nonEventText.Len())])
		}

		if cfg.drainAfterDisconnect {
			eventType := ""
			var eventData strings.Builder
			hasData := false
			emitEvent := func() bool {
				data := strings.TrimSpace(eventData.String())
				frameType := eventType
				eventData.Reset()
				eventType = ""
				hasData = false
				if data == "" {
					return true
				}
				if data == "[DONE]" {
					info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
					logger.LogDebug(c, "received [DONE], stopping scanner")
					return false
				}

				info.StreamStatus.CaptureUpstreamSSEError(data, frameType, upstreamKey)
				if err := requestContext.Err(); err != nil {
					setRequestEndReason(err)
					if !canDrain() {
						return true
					}
				}
				select {
				case <-stopChan:
					return false
				case <-ctx.Done():
					return false
				default:
				}

				if requestContext.Err() == nil && info.IsFirstResponsePending() &&
					info.StreamStatus.UpstreamErrorMessage() == "" &&
					(cfg.isFirstResponse == nil || cfg.isFirstResponse(data)) {
					info.SetFirstResponseTime()
				}
				info.ReceivedResponseCount++
				logger.LogDebug(c, "stream scanner data: %s", data)

				select {
				case dataChan <- streamFrame{data: data, eventType: frameType}:
					return true
				case <-ctx.Done():
					return false
				case <-stopChan:
					return false
				}
			}

			for scanner.Scan() {
				line := scanner.Text()
				ticker.Reset(streamingTimeout)
				// Some providers omit the blank line between independent JSON
				// events. Split only complete objects so multi-line data stays intact.
				if hasData && (strings.HasPrefix(line, "data:") || strings.HasPrefix(line, "event:") || line == "[DONE]") {
					pending := strings.TrimSpace(eventData.String())
					if pending == "[DONE]" || strings.HasSuffix(pending, "}") && gjson.Valid(pending) {
						if !emitEvent() {
							return
						}
					}
				}
				switch {
				case line == "[DONE]":
					info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
					return
				case line == "":
					if !emitEvent() {
						return
					}
				case strings.HasPrefix(line, "event:"):
					eventType = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
				case strings.HasPrefix(line, "data:"):
					payload := strings.TrimPrefix(line, "data:")
					payload, _ = strings.CutPrefix(payload, " ")
					nextLength := eventData.Len() + len(payload)
					if hasData {
						nextLength++
					}
					if nextLength > getScannerBufferSize() {
						info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonScannerErr, bufio.ErrTooLong)
						return
					}
					if hasData {
						eventData.WriteByte('\n')
					}
					eventData.WriteString(payload)
					hasData = true
				default:
					captureNonEventText(line)
				}
			}
			if scanner.Err() == nil && !emitEvent() {
				return
			}
		} else {
			eventType := ""
			var eventData strings.Builder
			for scanner.Scan() {
				data := scanner.Text()
				if data == "" {
					info.StreamStatus.CaptureUpstreamSSEError(eventData.String(), eventType, upstreamKey)
					eventData.Reset()
					eventType = ""
				} else if event, ok := strings.CutPrefix(data, "event:"); ok {
					eventType = strings.TrimSpace(event)
				}
				if payload, ok := strings.CutPrefix(data, "data:"); ok {
					info.StreamStatus.CaptureUpstreamSSEError(strings.TrimSpace(payload), eventType, upstreamKey)
					if info.StreamStatus.UpstreamErrorMessage() == "" && eventData.Len() < getScannerBufferSize() {
						payload, _ = strings.CutPrefix(payload, " ")
						eventData.WriteString(payload[:min(len(payload), getScannerBufferSize()-eventData.Len())])
						if eventData.Len() < getScannerBufferSize() {
							eventData.WriteByte('\n')
						}
					}
				}
				if err := requestContext.Err(); err != nil {
					setRequestEndReason(err)
					continue
				}
				select {
				case <-stopChan:
					return
				case <-ctx.Done():
					return
				default:
				}

				ticker.Reset(streamingTimeout)
				logger.LogDebug(c, "stream scanner data: %s", data)
				data, hasDataPrefix := strings.CutPrefix(data, "data:")
				data = strings.TrimSpace(data)
				if !hasDataPrefix && data != "[DONE]" {
					captureNonEventText(data)
					continue
				}
				if data == "" {
					continue
				}
				if data != "[DONE]" {
					if info.IsFirstResponsePending() && info.StreamStatus.UpstreamErrorMessage() == "" &&
						(cfg.isFirstResponse == nil || cfg.isFirstResponse(data)) {
						info.SetFirstResponseTime()
					}
					info.ReceivedResponseCount++
					select {
					case dataChan <- streamFrame{data: data, eventType: eventType}:
					case <-requestContext.Done():
						setRequestEndReason(requestContext.Err())
					case <-ctx.Done():
						return
					case <-stopChan:
						return
					}
				} else {
					info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
					logger.LogDebug(c, "received [DONE], stopping scanner")
					return
				}
			}
		}

		// Closing the upstream body is part of stopping the scanner. Its EOF or
		// read error must not replace the actual stop reason or add a false error.
		if ctx.Err() != nil {
			return
		}
		if cfg.drainAfterDisconnect {
			if resp.Request != nil && errors.Is(context.Cause(resp.Request.Context()), ErrStreamDrainTimeout) {
				info.StreamStatus.MarkUpstreamDrainTimeout()
			}
			readErr := scanner.Err()
			if !errors.Is(readErr, context.Canceled) {
				info.StreamStatus.RecordUpstreamReadEnd(readErr)
			}
		}
		if err := requestContext.Err(); err != nil {
			setRequestEndReason(err)
			return
		}
		if err := scanner.Err(); err != nil {
			if err != io.EOF {
				logger.LogError(c, common.LogText("scanner error: %s", err.Error()))
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonScannerErr, err)
			}
		}
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
	})

	requestDone := requestContext.Done()
	for {
		select {
		case <-ticker.C:
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonTimeout, nil)
			if canDrain() {
				info.StreamStatus.MarkUpstreamIdleTimeout()
			}
			goto finished
		case <-stopChan:
			goto finished
		case <-requestDone:
			setRequestEndReason(requestContext.Err())
			if !canDrain() {
				goto finished
			}
			requestDone = nil
		}
	}

finished:
	cleanup()
	if info.ReceivedResponseCount == receivedBefore && clientContext.Err() == nil {
		info.StreamStatus.MarkNoEvent(strings.ToValidUTF8(nonEventText.String(), ""), c.Writer.Size())
	}
	// All stream goroutines have joined. Done from a successfully delivered
	// protocol completion can now correct a cancellation that won while its
	// callback was still running. Bare EOF and failed writes never qualify.
	if sr.done && info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCompleted) &&
		info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone &&
		errors.Is(info.StreamStatus.EndError, context.Canceled) && !info.StreamStatus.HasErrors() {
		info.StreamStatus.EndReason = relaycommon.StreamEndReasonDone
		info.StreamStatus.EndError = nil
	}
	if info.StreamStatus.IsNormalEnd() && !info.StreamStatus.HasErrors() {
		logger.LogInfo(c, common.LogText("stream ended: %s", info.StreamStatus.Summary()))
	} else {
		logger.LogError(c, common.LogText("stream ended: %s, received=%d", info.StreamStatus.Summary(), info.ReceivedResponseCount))
	}
}
