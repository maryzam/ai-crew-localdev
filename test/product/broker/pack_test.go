package broker_test

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	packCommit   = 1
	packBlob     = 3
	packOfsDelta = 6
	baseBlobSize = 16 << 20
	copiedChunk  = 8 << 20
	chunksCopied = 64
)

func packEntry(kind byte, payload, afterHeader []byte) []byte {
	size := len(payload)
	current := kind<<4 | byte(size&0x0f)
	size >>= 4
	var entry []byte
	for size > 0 {
		entry = append(entry, current|0x80)
		current = byte(size & 0x7f)
		size >>= 7
	}
	entry = append(append(entry, current), afterHeader...)
	var compressed bytes.Buffer
	writer := zlib.NewWriter(&compressed)
	_, _ = writer.Write(payload)
	_ = writer.Close()
	return append(entry, compressed.Bytes()...)
}

func backwardOffset(distance int) []byte {
	encoded := []byte{byte(distance & 0x7f)}
	for distance >>= 7; distance > 0; distance >>= 7 {
		distance--
		encoded = append([]byte{0x80 | byte(distance&0x7f)}, encoded...)
	}
	return encoded
}

func deltaSize(size int) []byte {
	var encoded []byte
	for {
		current := byte(size & 0x7f)
		size >>= 7
		if size == 0 {
			return append(encoded, current)
		}
		encoded = append(encoded, current|0x80)
	}
}

func inflatingDelta(serial int) []byte {
	delta := append(deltaSize(baseBlobSize), deltaSize(chunksCopied*copiedChunk+serial+1)...)
	for range chunksCopied {
		delta = append(delta, 0x80|0x40, byte(copiedChunk>>16))
	}
	return append(delta, 0x80|0x10, byte(serial+1))
}

func bundleThatIsCheapToSendAndCostlyToUnpack(parent, tree, ref string, deltas int) string {
	commit := "tree " + tree + "\nparent " + parent + "\nauthor agent <agent@example.invalid> 1700000000 +0000\ncommitter agent <agent@example.invalid> 1700000000 +0000\n\ncostly\n"
	identity := sha1.Sum([]byte("commit " + strconv.Itoa(len(commit)) + "\x00" + commit))
	pack := append([]byte("PACK"), binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 2), uint32(deltas+2))...)
	pack = append(pack, packEntry(packCommit, []byte(commit), nil)...)
	baseAt := len(pack)
	pack = append(pack, packEntry(packBlob, make([]byte, baseBlobSize), nil)...)
	for serial := range deltas {
		pack = append(pack, packEntry(packOfsDelta, inflatingDelta(serial), backwardOffset(len(pack)-baseAt))...)
	}
	trailer := sha1.Sum(pack)
	return "# v2 git bundle\n-" + parent + " base\n" + hex.EncodeToString(identity[:]) + " " + ref + "\n\n" + string(append(pack, trailer[:]...))
}

func processesWorkingUnder(dir string) []string {
	entries, _ := os.ReadDir("/proc")
	var found []string
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		if cwd, err := os.Readlink(filepath.Join("/proc", entry.Name(), "cwd")); err == nil && strings.HasPrefix(cwd, dir) {
			command, _ := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
			found = append(found, fmt.Sprintf("%s %s", entry.Name(), bytes.ReplaceAll(command, []byte{0}, []byte(" "))))
		}
	}
	return found
}
