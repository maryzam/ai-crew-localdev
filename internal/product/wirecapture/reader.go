package wirecapture

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/maryzam/ai-crew-localdev/internal/product/evidence"
)

type Summary struct {
	Enabled     *bool
	Exchanges   int
	Incomplete  int
	Malformed   int
	Failed      uint64
	WireBytes   int64
	StoredBytes int64
}

func Summarize(root *evidence.Root, run string) (Summary, error) {
	var summary Summary
	dir, err := root.RunDir(run)
	if err != nil {
		return summary, err
	}
	wire := filepath.Join(dir, evidence.WireDir)
	summary.StoredBytes, err = evidence.Size(wire)
	if err != nil {
		return summary, err
	}
	summary.Malformed, err = evidence.EachLine(filepath.Join(wire, exchangesFile), func(line []byte) error {
		var exchange Exchange
		if err := json.Unmarshal(line, &exchange); err != nil {
			return err
		}
		summary.Exchanges++
		summary.WireBytes += exchange.Request.Bytes + exchange.Response.Bytes
		if !exchange.Request.Complete || !exchange.Response.Complete {
			summary.Incomplete++
		}
		return nil
	})
	if err != nil {
		return summary, err
	}
	failures := map[string]uint64{}
	_, err = root.RunEvents(run, func(event evidence.RunEvent) {
		if event.Event != CaptureEvent {
			return
		}
		var state snapshot
		if json.Unmarshal(event.Data, &state) != nil {
			return
		}
		enabled := state.Enabled
		summary.Enabled = &enabled
		failures[state.Instance] = state.Failed
	})
	for _, failed := range failures {
		summary.Failed += failed
	}
	return summary, err
}

var ErrUnreadableRecords = errors.New("wire capture has unreadable records")

func Each(root *evidence.Root, run string, visit func(Exchange, []byte, []byte) error) error {
	dir, err := root.RunDir(run)
	if err != nil {
		return err
	}
	wire := filepath.Join(dir, evidence.WireDir)
	pack, err := openPackForReading(filepath.Join(wire, packFile))
	if err != nil {
		return err
	}
	defer pack.close()
	var failure error
	malformed, err := evidence.EachLine(filepath.Join(wire, exchangesFile), func(line []byte) error {
		var exchange Exchange
		if err := json.Unmarshal(line, &exchange); err != nil {
			return err
		}
		if failure != nil {
			return nil
		}
		request, err := pack.body(exchange.Request)
		if err != nil {
			failure = fmt.Errorf("exchange %s request: %w", exchange.ID, err)
			return nil
		}
		response, err := pack.body(exchange.Response)
		if err != nil {
			failure = fmt.Errorf("exchange %s response: %w", exchange.ID, err)
			return nil
		}
		failure = visit(exchange, request, response)
		return nil
	})
	if malformed > 0 {
		failure = errors.Join(failure, fmt.Errorf("%w: %d omitted", ErrUnreadableRecords, malformed))
	}
	return errors.Join(err, failure)
}

type packReader struct {
	file *os.File
	size int64
}

func openPackForReading(path string) (*packReader, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return &packReader{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open wire chunks: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("inspect wire chunks: %w", err)
	}
	return &packReader{file: file, size: info.Size()}, nil
}

func (p *packReader) close() {
	if p.file != nil {
		_ = p.file.Close()
	}
}

func (p *packReader) holds(offset, length int64) bool {
	if offset <= p.size-length {
		return true
	}
	if info, err := p.file.Stat(); err == nil {
		p.size = info.Size()
	}
	return offset <= p.size-length
}

func (p *packReader) body(body Body) ([]byte, error) {
	if body.Stored < 0 || body.Stored > maxBodyBytes {
		return nil, fmt.Errorf("recorded size %d is outside the %d byte body limit", body.Stored, maxBodyBytes)
	}
	if p.file == nil && len(body.Extents) > 0 {
		return nil, errors.New("wire chunks are missing")
	}
	var total int64
	for _, location := range body.Extents {
		offset, length := location[0], location[1]
		if offset < 0 || length <= 0 || length > body.Stored-total {
			return nil, errors.New("recorded extents do not match the stored size")
		}
		if !p.holds(offset, length) {
			return nil, errors.New("recorded extents point past the end of the wire chunks")
		}
		total += length
	}
	if total != body.Stored {
		return nil, errors.New("recorded extents do not match the stored size")
	}
	content := make([]byte, body.Stored)
	var filled int64
	for _, location := range body.Extents {
		if _, err := p.file.ReadAt(content[filled:filled+location[1]], location[0]); err != nil {
			return nil, fmt.Errorf("read wire chunks: %w", err)
		}
		filled += location[1]
	}
	digest := sha256.Sum256(content)
	if hex.EncodeToString(digest[:]) != body.SHA256 {
		return nil, errors.New("stored bytes do not match the recorded SHA-256")
	}
	return content, nil
}
