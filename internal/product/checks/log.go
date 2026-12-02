package checks

import (
	"errors"
	"os"

	"github.com/maryzam/ai-crew-localdev/internal/product/securefile"
)

type capturedLog struct {
	file      *os.File
	written   int64
	truncated bool
	tail      []byte
}

func openLog(path string) (*capturedLog, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	return &capturedLog{file: file}, err
}

func (l *capturedLog) Write(data []byte) (int, error) {
	room := max(LogLimit-l.written, 0)
	kept := data[:min(int64(len(data)), room)]
	if _, err := l.file.Write(kept); err != nil {
		return 0, err
	}
	l.written += int64(len(kept))
	l.truncated = l.truncated || len(kept) < len(data)
	l.tail = append(l.tail, data...)
	if len(l.tail) > 2*TailLimit {
		l.tail = append([]byte(nil), l.tail[len(l.tail)-TailLimit:]...)
	}
	return len(data), nil
}

func (l *capturedLog) close(tailPath string) error {
	tail := l.tail[max(len(l.tail)-TailLimit, 0):]
	return errors.Join(l.file.Sync(), l.file.Close(), securefile.WriteOwnerOnly(tailPath, tail))
}
