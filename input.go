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
	// powershell 5.1 writes UTF-16 with > and Out-File, and UTF-32 with -Encoding UTF32, each with a byte-order mark
	head, _ := reader.Peek(4)
	size, order := unicodeMark(head)
	if size != 0 {
		data, err := io.ReadAll(reader)
		if err != nil {
			return nil, err
		}
		decoded, err := decodeUnicode(path, data, size, order)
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
		// powershell 5.1 >> appends UTF-16 without a byte-order mark, even to a UTF-8 list
		if strings.IndexByte(text, 0) >= 0 {
			return nil, mixedEncodings(path, line, "found NUL bytes")
		}
		target := strings.TrimSpace(text)
		if target == "" || strings.HasPrefix(target, "#") {
			continue
		}
		// powershell 5.1 Add-Content and Set-Content write the ANSI code page to a list without a byte-order mark,
		// and cmd's echo the OEM one, so a non-ASCII URL would be checked with the wrong bytes
		if !utf8.ValidString(target) {
			return nil, mixedEncodings(path, line, "found a URL that is not UTF-8")
		}
		u, err := url.Parse(target)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
			u.User != nil || strings.Contains(target, "#") {
			// ASCII written as 8-bit text, or as UTF-16 in the other byte order, reads in a UTF-16 list as characters
			// that each hold one or two of its bytes, none of them ASCII
			if size == 2 && strings.IndexFunc(target, func(r rune) bool { return r < utf8.RuneSelf }) < 0 {
				return nil, mixedEncodings(path, line, "found text in another encoding")
			}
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

// unicodeMark returns the code unit size in bytes and the byte order named by a UTF-16 or UTF-32 byte-order mark at
// the start of head, or a size of 0
func unicodeMark(head []byte) (int, binary.ByteOrder) {
	switch {
	case bytes.HasPrefix(head, []byte{0xFF, 0xFE, 0, 0}):
		// also UTF-16 LE followed by NUL, but a list never contains NUL
		return 4, binary.LittleEndian
	case bytes.HasPrefix(head, []byte{0, 0, 0xFE, 0xFF}):
		return 4, binary.BigEndian
	case bytes.HasPrefix(head, []byte{0xFF, 0xFE}):
		return 2, binary.LittleEndian
	case bytes.HasPrefix(head, []byte{0xFE, 0xFF}):
		return 2, binary.BigEndian
	}
	return 0, nil
}

// mixedEncodings reports a line that is not text in the list's encoding, usually because powershell 5.1 >>, Out-File
// -Append or cmd's echo >> added it in their own encoding
func mixedEncodings(path string, line int, problem string) error {
	return fmt.Errorf("%s:%d: %s, which usually means the list mixes encodings; save it as UTF-8", path, line, problem)
}

// decodeUnicode converts UTF-16 or UTF-32 text that starts with a byte-order mark to UTF-8 without the mark
func decodeUnicode(path string, data []byte, size int, order binary.ByteOrder) ([]byte, error) {
	text := make([]byte, 0, len(data))
	line := 1
	invalid := func() error { return mixedEncodings(path, line, fmt.Sprintf("invalid UTF-%d text", size*8)) }
	for i := size; i < len(data); i += size {
		if i+size > len(data) {
			return nil, invalid()
		}
		var r rune
		if size == 4 {
			r = rune(order.Uint32(data[i:]))
			if !utf8.ValidRune(r) {
				return nil, invalid()
			}
		} else if r = rune(order.Uint16(data[i:])); utf16.IsSurrogate(r) {
			// a valid surrogate pair is a high half followed by a low half
			pair := utf8.RuneError
			if i+3 < len(data) {
				pair = utf16.DecodeRune(r, rune(order.Uint16(data[i+2:])))
				i += 2
			}
			if pair == utf8.RuneError {
				return nil, invalid()
			}
			r = pair
		} else if r == 0x0A00 || r >= 0x2F00 && r <= 0x2FFF {
			// ASCII written in the other byte order, or as 8-bit text such as UTF-8, reads as other characters: a line
			// break in the other byte order as U+0A00, which is unassigned (Unicode 18.0), and the // of every URL as
			// at least one character from U+2F00 to U+2FFF, the Kangxi radicals and ideographic description
			// characters, which a URL list does not use
			return nil, mixedEncodings(path, line, "found text in another encoding")
		}
		if r == '\n' {
			line++
		}
		text = utf8.AppendRune(text, r)
	}
	return text, nil
}
