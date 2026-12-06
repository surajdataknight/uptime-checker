package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"
)

func targetFile(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "urls.txt")
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCLIInterrupted(t *testing.T) {
	deadline, release := context.WithTimeout(context.Background(), 5*time.Second)
	blocked := make(chan struct{})
	disconnected := make(chan struct{})
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/down":
			w.WriteHeader(503)
		case "/blocked":
			close(blocked)
			select {
			case <-r.Context().Done():
				close(disconnected)
			case <-deadline.Done():
			}
		}
	}))
	defer server.Close()
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := targetFile(t, server.URL+"/down\n"+server.URL+"/blocked\n"+server.URL+"/queued\n"+server.URL+"/queued")
	var out, diag bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- runCLI(ctx, []string{"-file", path, "-workers", "1", "-timeout", "1m"}, &out, &diag) }()
	select {
	case <-blocked:
		cancel()
	case <-deadline.Done():
		t.Fatal("handler never started")
	}
	select {
	case <-disconnected:
	case <-deadline.Done():
		t.Fatal("handler never observed cancellation")
	}
	select {
	case code := <-done:
		if code != 130 || hits.Load() != 2 || diag.Len() != 0 {
			t.Fatalf("exit=%d requests=%d stderr=%q", code, hits.Load(), &diag)
		}
	case <-deadline.Done():
		t.Fatal("CLI did not return")
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "DOWN") || !strings.Contains(lines[0], "/down") ||
		!strings.HasPrefix(lines[1], "CANCELED") || !strings.Contains(lines[1], "/blocked  context canceled") ||
		!strings.HasPrefix(lines[3], "Total: 4 | Up: 0 | Down: 1 | Timeout: 0 | Error: 0 | Canceled: 1 | Skipped: 2 | Elapsed:") {
		t.Fatalf("unexpected interruption report:\n%s", &out)
	}
}

func TestReadTargets(t *testing.T) {
	path := targetFile(t, "  # ignored\r\n\r\n https://example.org/a \r\nhttp://localhost:1\nhttp://[::1]:65535/\nhttps://example.org/a\n")
	got, err := readTargets(path)
	want := []string{"https://example.org/a", "http://localhost:1", "http://[::1]:65535/", "https://example.org/a"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestCLIByteOrderMark(t *testing.T) {
	const bom = "\xef\xbb\xbf"
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	for _, contents := range []string{bom + server.URL + "\r\n", bom + "# list\r\n" + server.URL + "\r\n"} {
		var out, diag bytes.Buffer
		if code := runCLI(context.Background(), []string{"-file", targetFile(t, contents)}, &out, &diag); code != 0 ||
			!strings.Contains(out.String(), "Total: 1 | Up: 1 |") || diag.Len() != 0 {
			t.Errorf("%q: code=%d stdout=%q stderr=%q", contents, code, &out, &diag)
		}
	}
	// the mark is only skipped at the start of the file
	path := targetFile(t, server.URL+"\n"+bom+server.URL)
	var out, diag bytes.Buffer
	if code := runCLI(context.Background(), []string{"-file", path}, &out, &diag); code != 2 || !strings.Contains(diag.String(), path+":2:") {
		t.Fatalf("mark on line 2: code=%d stderr=%q", code, &diag)
	}
}

// utf16Data encodes units in the given byte order after a byte-order mark
func utf16Data(order binary.AppendByteOrder, units []uint16) []byte {
	data := order.AppendUint16(nil, 0xFEFF)
	for _, unit := range units {
		data = order.AppendUint16(data, unit)
	}
	return data
}

// utf32Data encodes runes in the given byte order after a byte-order mark
func utf32Data(order binary.AppendByteOrder, runes []rune) []byte {
	data := order.AppendUint32(nil, 0xFEFF)
	for _, r := range runes {
		data = order.AppendUint32(data, uint32(r))
	}
	return data
}

func TestReadTargetsUnicode(t *testing.T) {
	list := "  # ignored \u2713 \U0001F680\r\n\r\n https://example.org/a \r\nhttp://localhost:1\nhttps://example.org/caf\u00e9/\U0001F680\r\n"
	want, err := readTargets(targetFile(t, list))
	if err != nil || len(want) != 3 {
		t.Fatalf("UTF-8 list: %q, %v", want, err)
	}
	orders := map[string]binary.AppendByteOrder{"LE": binary.LittleEndian, "BE": binary.BigEndian}
	for name, order := range orders {
		for encoding, data := range map[string][]byte{
			"UTF-16": utf16Data(order, utf16.Encode([]rune(list))),
			"UTF-32": utf32Data(order, []rune(list)),
		} {
			got, err := readTargets(targetFile(t, string(data)))
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s %s: got %q, %v; want %q", encoding, name, got, err, want)
			}
		}
	}

	units := func(s string) []uint16 { return utf16.Encode([]rune(s)) }
	for _, bad := range []struct {
		name string
		data []byte
		want string // diagnostic after the path
	}{
		{"invalid URL", utf16Data(binary.LittleEndian, units("http://a.example/\r\n# c\r\nftp://x\r\n")), ":3: expected an absolute"},
		{"lone high half", utf16Data(binary.LittleEndian, append(units("http://a.example/\r\nhttp://b.example/"), 0xD83D, 'x')), ":2: invalid UTF-16"},
		{"lone low half", utf16Data(binary.BigEndian, append(units("# c"), 0xDE80)), ":1: invalid UTF-16"},
		{"high half at the end", utf16Data(binary.LittleEndian, append(units("http://a.example/\n\n"), 0xD83D)), ":3: invalid UTF-16"},
		{"odd byte count", append(utf16Data(binary.LittleEndian, units("http://a.example/\n")), 'h'), ":2: invalid UTF-16"},
		{"mark only", utf16Data(binary.LittleEndian, nil), ": no URLs found"},
		{"UTF-32 invalid URL", utf32Data(binary.BigEndian, []rune("# c\nftp://x\n")), ":2: expected an absolute"},
		{"UTF-32 above the last code point", utf32Data(binary.LittleEndian, append([]rune("http://a.example/\r\n"), 0x110000)), ":2: invalid UTF-32"},
		{"UTF-32 top bit set", utf32Data(binary.BigEndian, append([]rune("http://a.example/\n\n"), -1)), ":3: invalid UTF-32"},
		{"UTF-32 surrogate half", utf32Data(binary.BigEndian, append([]rune("# c"), 0xD800)), ":1: invalid UTF-32"},
		{"UTF-32 short unit", append(utf32Data(binary.LittleEndian, []rune("http://a.example/\n")), 'h', 0), ":2: invalid UTF-32"},
		{"UTF-32 mark only", utf32Data(binary.BigEndian, nil), ": no URLs found"},
	} {
		path := targetFile(t, string(bad.data))
		if got, err := readTargets(path); err == nil || !strings.HasPrefix(err.Error(), path+bad.want) {
			t.Errorf("%s: got %q, %v; want %q", bad.name, got, err, path+bad.want)
		}
	}

	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	for name, order := range orders {
		list := "# list\r\n" + server.URL + "\r\n"
		for encoding, data := range map[string][]byte{"UTF-16": utf16Data(order, units(list)), "UTF-32": utf32Data(order, []rune(list))} {
			path := targetFile(t, string(data))
			var out, diag bytes.Buffer
			if code := runCLI(context.Background(), []string{"-file", path}, &out, &diag); code != 0 ||
				!strings.Contains(out.String(), "Total: 1 | Up: 1 |") || diag.Len() != 0 {
				t.Errorf("%s %s run: code=%d stdout=%q stderr=%q", encoding, name, code, &out, &diag)
			}
		}
	}
}

func TestReadTargetsMixedEncodings(t *testing.T) {
	// windows powershell 5.1 >> appends UTF-16 LE without a byte-order mark
	units := func(s string) []uint16 { return utf16.Encode([]rune(s)) }
	appended := utf16Data(binary.LittleEndian, units("http://b.example/\r\n"))[2:]
	// powershell's Out-File -Append -Encoding UTF8 and cmd's echo >> add 8-bit text; an even byte count reads as whole
	// UTF-16 units
	eightBit := []byte("http://bb.example/\r\n")
	for _, mixed := range []struct {
		name string
		data []byte
		want string // diagnostic after the path
	}{
		{"UTF-8", append([]byte("http://a.example/\r\n"), appended...), ":2: found NUL bytes"},
		{"UTF-8 with a mark", append([]byte("\xef\xbb\xbf# list\r\n"), appended...), ":2: found NUL bytes"},
		{"no final line break", append([]byte("# list"), appended...), ":1: found NUL bytes"},
		{"comment after the break", append([]byte("http://a.example/\n"), utf16Data(binary.LittleEndian, utf16.Encode([]rune("# c\n")))[2:]...), ":2: found NUL bytes"},
		{"UTF-32 LE", append(utf32Data(binary.LittleEndian, []rune("# list\r\n")), appended...), ":2: invalid UTF-32"},
		{"UTF-32 BE", append(utf32Data(binary.BigEndian, []rune("# list\r\n")), appended...), ":2: invalid UTF-32"},
		{"UTF-16 without a mark", appended, ":1: found NUL bytes"},
		{"UTF-32 without a mark", utf32Data(binary.LittleEndian, []rune("http://a.example/\r\n"))[4:], ":1: found NUL bytes"},
		{"UTF-16 BE", append(utf16Data(binary.BigEndian, units("# list\r\n")), appended...), ":2: found text in another encoding"},
		{"UTF-16 BE, two lines appended", append(append(utf16Data(binary.BigEndian, units("# list\r\nhttp://a.example/\r\n")), appended...), appended...), ":3: found text in another encoding"},
		// without a final line break the appended text would join the last URL or comment
		{"UTF-16 BE, URL without a final line break", append(utf16Data(binary.BigEndian, units("http://a.example/")), appended...), ":1: found text in another encoding"},
		{"UTF-16 BE, comment without a final line break", append(utf16Data(binary.BigEndian, units("# list")), appended...), ":1: found text in another encoding"},
		{"UTF-16 LE, big-endian line appended", append(utf16Data(binary.LittleEndian, units("# list\r\n")), utf16Data(binary.BigEndian, units("http://b.example/\r\n"))[2:]...), ":2: found text in another encoding"},
		// with no line break in the appended text, the slashes of its URL give it away
		{"UTF-16 BE, URL appended without a line break", append(utf16Data(binary.BigEndian, units("http://a.example/")), appended[:len(appended)-4]...), ":1: found text in another encoding"},
		{"UTF-16 LE, 8-bit line", append(utf16Data(binary.LittleEndian, units("# list\r\n")), eightBit...), ":2: found text in another encoding"},
		{"UTF-16 BE, 8-bit line", append(utf16Data(binary.BigEndian, units("# list\r\n")), eightBit...), ":2: found text in another encoding"},
		{"UTF-16 LE, 8-bit line at an odd offset", append(utf16Data(binary.LittleEndian, units("# list")), append([]byte("x"), eightBit[:len(eightBit)-1]...)...), ":1: found text in another encoding"},
		{"UTF-16 BE, 8-bit line joining a comment", append(utf16Data(binary.BigEndian, units("# list")), eightBit...), ":1: found text in another encoding"},
		// a line with no URL has no slashes, but on its own line it holds no ASCII
		{"UTF-16 LE, 8-bit comment", append(utf16Data(binary.LittleEndian, units("http://a.example/\r\n")), "# note\r\n"...), ":2: found text in another encoding"},
		{"UTF-16 BE, little-endian comment", append(utf16Data(binary.BigEndian, units("http://a.example/\r\n")), utf16Data(binary.LittleEndian, units("# note"))[2:]...), ":2: found text in another encoding"},
		{"UTF-8, ANSI URL", []byte("# list\r\nhttp://b.example/caf\xe9\r\n"), ":2: found a URL that is not UTF-8"},
		{"UTF-8 with a mark, OEM URL", []byte("\xef\xbb\xbfhttp://a.example/\r\nhttp://b.example/caf\x82\r\n"), ":2: found a URL that is not UTF-8"},
	} {
		path := targetFile(t, string(mixed.data))
		if got, err := readTargets(path); err == nil || !strings.HasPrefix(err.Error(), path+mixed.want) {
			t.Errorf("%s: got %q, %v; want %q", mixed.name, got, err, path+mixed.want)
		}
	}

	// code units with a zero byte, such as U+4E00, U+0100 and U+0D00, are still read in both byte orders
	list := append(append([]rune("# "), 0x4E00, 0x0100, 0x0D00), []rune("\r\nhttp://a.example/\r\n")...)
	for name, order := range map[string]binary.AppendByteOrder{"LE": binary.LittleEndian, "BE": binary.BigEndian} {
		got, err := readTargets(targetFile(t, string(utf16Data(order, utf16.Encode(list)))))
		if err != nil || len(got) != 1 || got[0] != "http://a.example/" {
			t.Errorf("UTF-16 %s with zero bytes in code units: got %q, %v", name, got, err)
		}
	}
	// a comment may hold any text: ANSI, or in UTF-8 the Kangxi radicals a UTF-16 list rejects
	for name, data := range map[string]string{"ANSI comment": "# caf\xe9\r\nhttp://a.example/\r\n", "UTF-8 Kangxi radical": "# ⼀\r\nhttp://a.example/\r\n"} {
		if got, err := readTargets(targetFile(t, data)); err != nil || len(got) != 1 || got[0] != "http://a.example/" {
			t.Errorf("%s: got %q, %v", name, got, err)
		}
	}
	// a UTF-16 line that fails with ASCII in it keeps the URL message
	path := targetFile(t, string(utf16Data(binary.LittleEndian, units("http://a.example/\r\n一.example\r\n"))))
	if got, err := readTargets(path); err == nil || !strings.HasPrefix(err.Error(), path+":2: expected an absolute") {
		t.Errorf("UTF-16 host without a scheme: got %q, %v", got, err)
	}
}

func TestCLIValidation(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer server.Close()
	for _, bad := range []string{
		"ftp://invalid", "://", "/relative", "http:///path",
		"https://user:secret@example.org", server.URL + "#", server.URL + "#fragment",
		"http://localhost:0/", "http://localhost:/", "http://localhost:invalid/",
		"http://localhost:65536/", "http://[::1]:65536/",
		strings.Repeat("x", 70000), // exceeds the scanner's line limit
	} {
		path := targetFile(t, server.URL+"\n# comment\n"+bad)
		var out, diag bytes.Buffer
		code := runCLI(context.Background(), []string{"-file", path}, &out, &diag)
		if code != 2 || out.Len() != 0 || !strings.Contains(diag.String(), path+":3:") {
			t.Fatalf("invalid line: code=%d stdout=%q stderr=%q", code, &out, &diag)
		}
	}
	valid := targetFile(t, server.URL)
	for _, args := range [][]string{
		nil,
		{"-file"},
		{"-file", targetFile(t, " # none\n")},
		{"-file", filepath.Join(t.TempDir(), "missing")},
		{"-file", valid, "-unknown"},
		{"-file", valid, "extra"},
		{"-file", valid, "-workers", "0"},
		{"-file", valid, "-workers", "x"},
		{"-file", valid, "-timeout", "-1s"},
		{"-file", valid, "-timeout", "5"},
	} {
		var out, diag bytes.Buffer
		if code := runCLI(context.Background(), args, &out, &diag); code != 2 || out.Len() != 0 || diag.Len() == 0 {
			t.Errorf("%v: code=%d stdout=%q stderr=%q", args, code, &out, &diag)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("validation made %d requests", hits.Load())
	}
}

func TestCLIExitCodes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/down" {
			w.WriteHeader(503)
		}
	}))
	defer server.Close()
	for _, tc := range []struct {
		args     []string
		code     int
		contains string
	}{
		{[]string{"-h"}, 0, "Usage"},
		{[]string{"-file", targetFile(t, server.URL)}, 0, "Up: 1"},
		{[]string{"-file", targetFile(t, server.URL+"\n"+server.URL+"/down")}, 1, "Up: 1 | Down: 1"},
	} {
		var output bytes.Buffer
		if got := runCLI(context.Background(), tc.args, &output, &output); got != tc.code || !strings.Contains(output.String(), tc.contains) {
			t.Errorf("got exit %d and %q", got, output.String())
		}
	}
}
