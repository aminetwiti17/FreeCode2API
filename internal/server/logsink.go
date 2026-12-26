package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// logSink 把请求日志以 JSONL 追加到文件，按大小滚动（保留 keep 个历史文件）。
//
// 内存环形日志（300 条）重启即失，线上排障只能翻进程日志；落盘后可按账号/模型/
// 时间回溯。写失败静默降级（日志不是关键路径）。
type logSink struct {
	mu      sync.Mutex
	path    string
	file    *os.File
	size    int64
	maxSize int64
	keep    int
}

const (
	logSinkMaxSize = 32 << 20
	logSinkKeep    = 5
)

// openLogSink 打开日志文件；path 为空时落在状态文件同目录的 requests.jsonl。
func openLogSink(path, statePath string) *logSink {
	if path == "" && statePath == "" {
		return nil
	}
	if path == "" {
		path = filepath.Join(filepath.Dir(statePath), "requests.jsonl")
	}
	s := &logSink{path: path, maxSize: logSinkMaxSize, keep: logSinkKeep}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil
	}
	s.file = f
	if st, err := f.Stat(); err == nil {
		s.size = st.Size()
	}
	return s
}

// Write 追加一条日志。
func (s *logSink) Write(e LogEntry) {
	if s == nil {
		return
	}
	line, err := json.Marshal(e)
	if err != nil {
		return
	}
	line = append(line, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return
	}
	n, err := s.file.Write(line)
	if err == nil {
		s.size += int64(n)
	}
	if s.size >= s.maxSize {
		s.rotateLocked()
	}
}

func (s *logSink) rotateLocked() {
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	for i := s.keep - 1; i >= 1; i-- {
		_ = os.Rename(s.path+"."+itoa(i), s.path+"."+itoa(i+1))
	}
	_ = os.Rename(s.path, s.path+".1")
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	s.file = f
	s.size = 0
}

func (s *logSink) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
}
