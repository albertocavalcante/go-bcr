// Package source inspects source archives without extracting them to disk.
package source

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"strings"
	"unicode"
)

var (
	// ErrLimit indicates that an archive exceeds a caller-supplied limit.
	ErrLimit = errors.New("archive limit exceeded")
	// ErrTrailingData indicates another gzip member or data after the archive.
	ErrTrailingData = errors.New("trailing archive data")
)

// Limits bounds work on a single archive. All fields must be positive.
// CompressedBytes and TarBytes must leave room for a one-byte overrun check.
type Limits struct {
	CompressedBytes int64 // Entire gzip stream, including the trailer.
	TarBytes        int64 // Decompressed bytes, including headers and padding.
	FileBytes       int64 // Logical size of the selected file.
	Entries         int   // Headers returned by archive/tar.
}

// File holds the original file bytes and the SHA-256 integrity of the entire archive.
type File struct {
	Data      []byte
	Integrity string
}

// ReadTarGz reads one regular file by its exact slash-separated archive path.
// It accepts one gzip member and returns an error wrapping fs.ErrNotExist if the file is absent.
// Entries may start with ./ but the requested name must be a clean relative path.
// The reader rejects unsafe paths and ambiguous spellings along the requested path.
func ReadTarGz(r io.Reader, name string, limits Limits) (File, error) {
	if !validPath(name) {
		return File{}, fmt.Errorf("invalid archive path %q", name)
	}
	if limits.CompressedBytes <= 0 || limits.CompressedBytes == math.MaxInt64 ||
		limits.TarBytes <= 0 || limits.TarBytes == math.MaxInt64 ||
		limits.FileBytes <= 0 || limits.Entries <= 0 {
		return File{}, errors.New("invalid archive limits")
	}

	// The extra byte distinguishes a stream ending exactly at the limit from a truncated read.
	compressed := &io.LimitedReader{R: r, N: limits.CompressedBytes + 1}
	sum := sha256.New()
	input := bufio.NewReader(io.TeeReader(compressed, sum))
	data, err := readMember(input, name, limits)
	if compressed.N == 0 {
		return File{}, fmt.Errorf("%w: compressed bytes", ErrLimit)
	}
	if err != nil {
		return File{}, err
	}
	return File{Data: data, Integrity: "sha256-" + base64.StdEncoding.EncodeToString(sum.Sum(nil))}, nil
}

func readMember(input *bufio.Reader, name string, limits Limits) ([]byte, error) {
	gz, err := gzip.NewReader(input)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	gz.Multistream(false)
	stream := &io.LimitedReader{R: gz, N: limits.TarBytes + 1}
	data, err := readFile(tar.NewReader(stream), name, limits)
	if err == nil {
		// tar.Reader stops at the end marker. Drain zero padding and verify the gzip checksum.
		_, err = io.Copy(zeroPadding{}, stream)
	}
	if stream.N == 0 {
		return nil, fmt.Errorf("%w: decompressed bytes", ErrLimit)
	}
	if err != nil {
		return nil, err
	}
	if _, err = input.Peek(1); err == nil {
		return nil, ErrTrailingData
	} else if err != io.EOF {
		return nil, err
	}
	if data == nil {
		return nil, fmt.Errorf("%s: %w", name, fs.ErrNotExist)
	}
	return data, nil
}

type zeroPadding struct{}

func (zeroPadding) Write(p []byte) (int, error) {
	for i, b := range p {
		if b != 0 {
			return i, ErrTrailingData
		}
	}
	return len(p), nil
}

func readFile(tr *tar.Reader, name string, limits Limits) ([]byte, error) {
	var data []byte
	for count := 0; ; count++ {
		h, err := tr.Next()
		if err == io.EOF {
			return data, nil
		}
		if err != nil {
			return nil, err
		}
		if count >= limits.Entries {
			return nil, fmt.Errorf("%w: entries", ErrLimit)
		}
		match, err := selected(h, name)
		if err != nil {
			return nil, err
		}
		if !match {
			continue
		}
		if data != nil {
			return nil, fmt.Errorf("duplicate archive entry %q", name)
		}
		if h.Size > limits.FileBytes {
			return nil, fmt.Errorf("%w: file %q", ErrLimit, name)
		}
		data, err = io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
	}
}

func validPath(name string) bool {
	return name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, "\\:") && strings.IndexFunc(name, unicode.IsControl) < 0
}

func selected(h *tar.Header, name string) (bool, error) {
	if h.Typeflag == tar.TypeDir && (h.Name == "." || h.Name == "./") {
		return false, nil
	}
	entry := strings.TrimPrefix(h.Name, "./")
	if h.Typeflag == tar.TypeDir {
		entry = strings.TrimSuffix(entry, "/")
	}
	if !validPath(entry) {
		return false, fmt.Errorf("invalid archive path %q", h.Name)
	}

	// An alias at any component can redirect the selected path on a case-insensitive system.
	path, remaining := entry, name
	for {
		part, rest, _ := strings.Cut(path, "/")
		want, tail, _ := strings.Cut(remaining, "/")
		switch {
		case part != want:
			if strings.EqualFold(part, want) {
				return false, fmt.Errorf("ambiguous archive path %q", entry)
			}
			return false, nil
		case rest == "" && tail == "":
			if h.Typeflag != tar.TypeReg {
				return false, fmt.Errorf("archive entry %q is not a regular file", entry)
			}
			return true, nil
		case rest == "":
			if h.Typeflag != tar.TypeDir {
				return false, fmt.Errorf("archive parent %q is not a directory", entry)
			}
			return false, nil
		case tail == "":
			return false, fmt.Errorf("archive entry %q has children", name)
		}
		path, remaining = rest, tail
	}
}
