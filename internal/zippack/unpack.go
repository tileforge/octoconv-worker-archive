package zippack

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"strings"
)

func Unpack(r io.ReaderAt, size int64, maxBytes int64) ([]string, [][]byte, error) {
	if size < 0 || maxBytes < 0 {
		return nil, nil, errors.New("zippack: unpack")
	}
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, nil, fmt.Errorf("zippack: unpack: %w", err)
	}
	files := make([]*zip.File, 0, len(zr.File))
	var declaredSum uint64
	for _, file := range zr.File {
		if file.Mode()&fs.ModeSymlink != 0 {
			return nil, nil, errors.New("zippack: symlink")
		}
		if directoryEntry(file) {
			if err := validateName(strings.TrimSuffix(file.Name, "/")); err != nil {
				return nil, nil, err
			}
			continue
		}
		if err := validateName(file.Name); err != nil {
			return nil, nil, err
		}
		if file.Flags&1 != 0 {
			return nil, nil, errors.New("zippack: encrypted")
		}
		if file.Method != zip.Store && file.Method != zip.Deflate {
			return nil, nil, errors.New("zippack: method")
		}
		if file.CompressedSize64 == 0 && file.UncompressedSize64 > 0 {
			return nil, nil, errors.New("zippack: unpack size")
		}
		if file.CompressedSize64 > 0 && file.CompressedSize64 <= math.MaxUint64/100 && file.UncompressedSize64 > 100*file.CompressedSize64 {
			return nil, nil, errors.New("zippack: unpack size")
		}
		if declaredSum > math.MaxUint64-file.UncompressedSize64 {
			declaredSum = math.MaxUint64
		} else {
			declaredSum += file.UncompressedSize64
		}
		if declaredSum > uint64(maxBytes) {
			return nil, nil, errors.New("zippack: unpack size")
		}
		files = append(files, file)
	}
	if len(files) == 0 || len(files) > maxMembers {
		return nil, nil, errors.New("zippack: member count")
	}
	names := make([]string, 0, len(files))
	payloads := make([][]byte, 0, len(files))
	var total int64
	for _, file := range files {
		declared := int64(file.UncompressedSize64)
		if declared < 0 || total > maxBytes-declared {
			return nil, nil, errors.New("zippack: unpack size")
		}
		rc, err := file.Open()
		if err != nil {
			return nil, nil, fmt.Errorf("zippack: unpack: %w", err)
		}
		body, readErr := io.ReadAll(io.LimitReader(rc, maxBytes-total+1))
		closeErr := rc.Close()
		if readErr != nil {
			return nil, nil, fmt.Errorf("zippack: unpack: %w", readErr)
		}
		if closeErr != nil {
			return nil, nil, fmt.Errorf("zippack: unpack: %w", closeErr)
		}
		if int64(len(body)) > maxBytes-total {
			return nil, nil, errors.New("zippack: unpack size")
		}
		total += int64(len(body))
		names = append(names, file.Name)
		payloads = append(payloads, body)
	}
	return names, payloads, nil
}

func directoryEntry(file *zip.File) bool {
	if strings.HasSuffix(file.Name, "/") {
		return true
	}
	return file.Mode()&fs.ModeDir != 0
}
