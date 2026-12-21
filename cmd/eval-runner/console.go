package main

import (
	"errors"
	"io"
	"os"
	"sync"
	"syscall"
	"time"
)

const maxPrivateConsoleBytes = 4 << 30

type boundedPrivateConsole struct {
	mu sync.Mutex
	*boundedRuntimeLog
}

func (w *boundedPrivateConsole) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.boundedRuntimeLog.Write(data)
}

type evaluationPipe struct{ file *os.File }

func (p evaluationPipe) Write(data []byte) (int, error) {
	if err := p.file.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return 0, err
	}
	return p.file.Write(data)
}

func evaluationConsole() (io.Writer, func(), error) {
	info, err := os.Stdout.Stat()
	if err != nil {
		return nil, func() {}, err
	}
	if os.Getenv("EVAL_PRIVATE_CONSOLE") != "" {
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Size() >= maxPrivateConsoleBytes {
			return nil, func() {}, errors.New("private evaluation console unavailable or over budget")
		}
		writer := &boundedPrivateConsole{boundedRuntimeLog: &boundedRuntimeLog{writer: os.Stdout, left: maxPrivateConsoleBytes - info.Size()}}
		return writer, func() {}, nil
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		return os.Stdout, func() {}, nil
	}
	// Reopen the pipe to make writes pollable without changing the parent's descriptor flags.
	file, err := os.OpenFile("/proc/self/fd/1", os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, func() {}, err
	}
	return evaluationPipe{file}, func() { _ = file.Close() }, nil
}
