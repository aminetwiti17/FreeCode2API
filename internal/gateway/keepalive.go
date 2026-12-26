package gateway

import (
	"io"
	"sync"
	"time"
)

// keepaliveInterval 是 SSE 空闲多久补一行保活注释。
const keepaliveInterval = 15 * time.Second

// KeepaliveWriter 在 SSE 空窗期写一行注释保活（`: keepalive`），避免中间代理
// 把长流（思考 / 工具执行停顿）判成空闲连接掐断。所有 Write / Flush 都串行化。
type KeepaliveWriter struct {
	mu        sync.Mutex
	w         io.Writer
	flushFn   func()
	lastWrite time.Time
	stop      chan struct{}
	wg        sync.WaitGroup
}

// NewKeepaliveWriter 包一层保活写入器；调用方结束后必须 Close。
func NewKeepaliveWriter(w io.Writer, flush func()) *KeepaliveWriter {
	k := &KeepaliveWriter{w: w, flushFn: flush, lastWrite: time.Now(), stop: make(chan struct{})}
	k.wg.Add(1)
	go func() {
		defer k.wg.Done()
		t := time.NewTicker(keepaliveInterval / 3)
		defer t.Stop()
		for {
			select {
			case <-k.stop:
				return
			case <-t.C:
				k.mu.Lock()
				if time.Since(k.lastWrite) >= keepaliveInterval {
					_, _ = io.WriteString(k.w, ": keepalive\n\n")
					k.lastWrite = time.Now()
					if k.flushFn != nil {
						k.flushFn()
					}
				}
				k.mu.Unlock()
			}
		}
	}()
	return k
}

func (k *KeepaliveWriter) Write(p []byte) (int, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	n, err := k.w.Write(p)
	k.lastWrite = time.Now()
	return n, err
}

// Flush 串行化地把缓冲刷给客户端。
func (k *KeepaliveWriter) Flush() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.flushFn != nil {
		k.flushFn()
	}
}

// Close 停掉保活协程（可重复调用）。
func (k *KeepaliveWriter) Close() {
	select {
	case <-k.stop:
	default:
		close(k.stop)
	}
	k.wg.Wait()
}
