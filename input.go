package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

func readTargets(path string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	var text io.Reader = reader
	// powershell 5.1 Out-File and > write UTF-16 with a byte-order mark
	if mark, _ := reader.Peek(2); bytes.Equal(mark, []byte{0xFF, 0xFE}) || bytes.Equal(mark, []byte{0xFE, 0xFF}) {
		data, err := io.ReadAll(reader)
		if err != nil {
			return nil, err
		}
		decoded, err := decodeUTF16(path, data)
		if err != nil {
			return nil, err
		}
		text = bytes.NewReader(decoded)
	}
	var targets []string
	scanner := bufio.NewScanner(text)
	line := 0
	for scanner.Scan() {
		line++
		text := scanner.Text()
		if line == 1 {
			// powershell 5.1 Set-Content -Encoding UTF8 starts the file with a byte-order mark
			text = strings.TrimPrefix(text, "\uFEFF")
		}
		target := strings.TrimSpace(text)
		if target == "" || strings.HasPrefix(target, "#") {
			continue
		}
		u, err := url.Parse(target)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
			u.User != nil || strings.Contains(target, "#") {
			return nil, fmt.Errorf("%s:%d: expected an absolute HTTP(S) URL with a hostname and no credentials or fragment", path, line)
		}
		if port := u.Port(); port != "" || strings.HasSuffix(u.Host, ":") {
			number, err := strconv.ParseUint(port, 10, 16)
			if err != nil || number == 0 {
				return nil, fmt.Errorf("%s:%d: expected a port number from 1 to 65535", path, line)
			}
		}
		targets = append(targets, target)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("%s:%d: %w", path, line+1, err)
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("%s: no URLs found", path)
	}
	return targets, nil
}

// decodeUTF16 converts UTF-16 that starts with a byte-order mark to UTF-8 without the mark
func decodeUTF16(path string, data []byte) ([]byte, error) {
	var order binary.ByteOrder = binary.LittleEndian
	if data[0] == 0xFE {
		order = binary.BigEndian
	}
	text := make([]byte, 0, len(data))
	line := 1
	for i := 2; i < len(data); i += 2 {
		if i+1 == len(data) {
			return nil, fmt.Errorf("%s:%d: invalid UTF-16 text", path, line)
		}
		r := rune(order.Uint16(data[i:]))
		if utf16.IsSurrogate(r) {
			// a valid surrogate pair is a high half followed by a low half
			pair := utf8.RuneError
			if i+3 < len(data) {
				pair = utf16.DecodeRune(r, rune(order.Uint16(data[i+2:])))
				i += 2
			}
			if pair == utf8.RuneError {
				return nil, fmt.Errorf("%s:%d: invalid UTF-16 text", path, line)
			}
			r = pair
		}
		if r == '\n' {
			line++
		}
		text = utf8.AppendRune(text, r)
	}
	return text, nil
}
