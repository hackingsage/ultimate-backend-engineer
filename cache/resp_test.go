package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
)

func respReader(s string) *bufio.Reader { return bufio.NewReader(strings.NewReader(s)) }

func respArgs(args ...string) [][]byte {
	var all [][]byte
	for _, a := range args {
		all = append(all, []byte(a))
	}
	return all
}

func respWritten(t testing.TB, v any) string {
	t.Helper()
	var out bytes.Buffer
	w := bufio.NewWriter(&out)
	if err := writeReply(w, v); err != nil {
		t.Fatal(err)
	}
	w.Flush()
	return out.String()
}

func TestReadCommand(t *testing.T) {
	big := strings.Repeat("x", maxArg)
	for _, c := range []struct {
		name, in string
		want     [][]byte
	}{
		{"array", "*2\r\n$3\r\nGET\r\n$1\r\nk\r\n", respArgs("GET", "k")},
		{"any bytes", "*2\r\n$4\r\n\r\n\x00*\r\n$0\r\n\r\n", respArgs("\r\n\x00*", "")},
		{"largest value", "*3\r\n$3\r\nSET\r\n$512\r\n" + big[:512] + "\r\n$1048576\r\n" + big + "\r\n", respArgs("SET", big[:512], big)},
		{"most arguments", "*64\r\n" + strings.Repeat("$1\r\na\r\n", 64), respArgs(strings.Split(strings.Repeat("a", 64), "")...)},
		{"typed", "PING\r\n", respArgs("PING")},
		{"typed, with spaces and only a newline", "  SET k\t v \n", respArgs("SET", "k", "v")},
		{"empty lines before it", "\r\n\n  \r\nPING\r\n", respArgs("PING")},
		{"longest typed", "GET " + big[:maxInline-6] + "\r\n", respArgs("GET", big[:maxInline-6])},
	} {
		// The smallest buffer that bufio allows, one byte at a time, and all at once.
		for _, r := range []*bufio.Reader{respReader(c.in), bufio.NewReaderSize(iotest.OneByteReader(strings.NewReader(c.in)), 16)} {
			got, err := readCommand(r)
			if err != nil || !reflect.DeepEqual(got, c.want) {
				t.Errorf("%s: got %.80q, %v", c.name, got, err)
			}
			if _, err := readCommand(r); err != io.EOF {
				t.Errorf("%s: after the last command: %v, want io.EOF", c.name, err)
			}
		}
	}
}

func TestReadCommandRefuses(t *testing.T) {
	big := strings.Repeat("x", maxArg)
	for name, in := range map[string]string{
		"no arguments":             "*0\r\n",
		"negative count":           "*-1\r\n",
		"count isn't a number":     "*x\r\n",
		"count with a sign":        "*+1\r\n$1\r\na\r\n",
		"65 arguments":             "*65\r\n" + strings.Repeat("$1\r\na\r\n", 65),
		"count beyond 64 bits":     "*99999999999999999999\r\n",
		"no carriage return":       "*1\n$1\r\na\r\n",
		"not a bulk string":        "*1\r\n:1\r\n",
		"empty header":             "*1\r\n\r\n",
		"null argument":            "*1\r\n$-1\r\n",
		"1 MiB and a byte":         "*1\r\n$1048577\r\n" + big + "x\r\n",
		"too much together":        "*2\r\n$1048576\r\n" + big + "\r\n$4096\r\n" + big[:4096] + "\r\n",
		"data longer than claimed": "*1\r\n$1\r\nabc\r\n",
		"endless header":           "*" + big + "\r\n",
		"typed, too long":          "GET " + big[:maxInline-5] + "\r\n",
		"typed, 65 arguments":      strings.Repeat("a ", 65) + "\r\n",
		"a browser":                "Host: localhost:7001\r\n",
		"a browser with a body":    "POST / HTTP/1.1\r\n",
	} {
		r := respReader(in)
		got, err := readCommand(r)
		if err == nil || err == io.EOF || errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%s: got %.40q, %v, want it refused", name, got, err)
		}
	}
}

// A web page can make a visitor's browser send any text to a port on the visitor's machine.
func TestReadCommandStopsBrowser(t *testing.T) {
	r := respReader("POST / HTTP/1.1\r\nhost: localhost:7001\r\nContent-Length: 9\r\n\r\nSET a b\r\n")
	for {
		cmd, err := readCommand(r)
		if err != nil {
			return
		}
		if string(cmd[0]) == "SET" {
			t.Fatal("the body of a web request was read as a command")
		}
	}
}

func TestReadHalf(t *testing.T) {
	for _, whole := range []string{"*2\r\n$3\r\nGET\r\n$1\r\nk\r\n", "PING\r\n"} {
		for i := 1; i < len(whole); i++ {
			if _, err := readCommand(respReader(whole[:i])); err != io.ErrUnexpectedEOF {
				t.Errorf("%q: got %v, want io.ErrUnexpectedEOF", whole[:i], err)
			}
		}
	}
	whole := "*2\r\n$1\r\nk\r\n:5\r\n"
	for i := 1; i < len(whole); i++ {
		if _, err := readReply(respReader(whole[:i])); err != io.ErrUnexpectedEOF {
			t.Errorf("reply %q: got %v, want io.ErrUnexpectedEOF", whole[:i], err)
		}
	}
	if _, err := readReply(respReader("")); err != io.EOF {
		t.Errorf("no reply: got %v, want io.EOF", err)
	}
}

// A client can claim a megabyte with ten bytes. That mustn't cost us a megabyte.
func TestClaimedLengthCostsNothing(t *testing.T) {
	for name, read := range map[string]func(){
		"command": func() { readCommand(respReader("*64\r\n$1048576\r\nabc")) },
		"reply":   func() { readReply(respReader("$1048576\r\nabc")) },
		"array":   func() { readReply(respReader("*1000000\r\n:1\r\n")) },
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range 100 {
			read()
		}
		runtime.ReadMemStats(&after)
		if each := (after.TotalAlloc - before.TotalAlloc) / 100; each > 20_000 {
			t.Errorf("%s: %d bytes allocated for a few that arrived", name, each)
		}
	}
}

func TestPipelining(t *testing.T) {
	var out bytes.Buffer
	w := bufio.NewWriter(&out)
	for i := range 3 {
		if err := writeCommand(w, []byte("GET"), fmt.Append(nil, i)); err != nil {
			t.Fatal(err)
		}
	}
	if out.Len() != 0 {
		t.Error("writeCommand flushed")
	}
	w.Flush()
	r := bufio.NewReader(&out)
	for i := range 3 {
		got, err := readCommand(r)
		if want := respArgs("GET", fmt.Sprint(i)); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("got %q, %v", got, err)
		}
		if more := r.Buffered() > 0; more != (i < 2) {
			t.Errorf("after command %d: more = %v", i, more)
		}
	}
}

// The arguments must survive the next read, which overwrites the reader's buffer.
func TestArgumentsAreCopies(t *testing.T) {
	r := bufio.NewReaderSize(strings.NewReader("GET first\r\n*1\r\n$5\r\nother\r\nGET third\r\n"), 16)
	first, _ := readCommand(r)
	second, _ := readCommand(r)
	readCommand(r)
	if string(first[1]) != "first" || string(second[0]) != "other" {
		t.Errorf("changed later: %q %q", first, second)
	}
	_ = append(first[0], "XXXX"...)
	if string(first[1]) != "first" {
		t.Error("the arguments share their memory")
	}
}

func TestReplies(t *testing.T) {
	for _, c := range []struct {
		v    any
		wire string
	}{
		{nil, "$-1\r\n"},
		{"OK", "+OK\r\n"},
		{respError("ERR no"), "-ERR no\r\n"},
		{int64(-7), ":-7\r\n"},
		{[]byte("a\r\nb"), "$4\r\na\r\nb\r\n"},
		{[]byte{}, "$0\r\n\r\n"},
		{[]any{}, "*0\r\n"},
		{[]any{int64(1), nil, []any{"x", []byte("y")}}, "*3\r\n:1\r\n$-1\r\n*2\r\n+x\r\n$1\r\ny\r\n"},
	} {
		if got := respWritten(t, c.v); got != c.wire {
			t.Errorf("%#v: wrote %q, want %q", c.v, got, c.wire)
		}
		got, err := readReply(respReader(c.wire))
		if err != nil || !reflect.DeepEqual(got, c.v) {
			t.Errorf("%q: read %#v, %v, want %#v", c.wire, got, err, c.v)
		}
	}
	if got, err := readReply(respReader("*-1\r\n")); got != nil || err != nil {
		t.Errorf("null array: %v, %v", got, err)
	}
	if err := writeReply(bufio.NewWriter(io.Discard), 1.5); err == nil {
		t.Error("a type that the protocol doesn't have was accepted")
	}
}

// Somebody's key in an error message must not become a second reply.
func TestReplyCantBreakFraming(t *testing.T) {
	for _, v := range []any{"a\r\n+b", respError("ERR unknown command 'x\r\n:1\n'")} {
		wire := respWritten(t, v)
		if strings.Count(wire, "\n") != 1 || strings.Count(wire, "\r") != 1 {
			t.Errorf("wrote %q", wire)
		}
	}
}

func TestReadReplyRefuses(t *testing.T) {
	for name, in := range map[string]string{
		"unknown kind":     "?1\r\n",
		"empty line":       "\r\n",
		"no return":        "+OK\n",
		"return inside":    "+O\rK\r\n",
		"not a number":     ":x\r\n",
		"length -2":        "$-2\r\n",
		"too large":        "$1048577\r\n",
		"too deep":         strings.Repeat("*1\r\n", 100) + ":1\r\n",
		"too many":         "*1048576\r\n" + strings.Repeat(":1\r\n", 1<<19),
		"too much":         "*2\r\n" + strings.Repeat("$1048576\r\n"+strings.Repeat("x", maxArg)+"\r\n", 2),
		"endless string":   "+" + strings.Repeat("x", maxInline) + "\r\n",
		"longer than said": "$1\r\nabc\r\n",
	} {
		got, err := readReply(respReader(in))
		if err == nil || errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%s: got %.40v, %v, want it refused", name, got, err)
		}
	}
}

func FuzzCommand(f *testing.F) {
	for _, s := range []string{"*2\r\n$3\r\nGET\r\n$1\r\nk\r\n", "SET a b\r\n", "\r\nPING\n", "*1\r\n$-1\r\n", "*64\r\n$1048576\r\nx"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, junk []byte) {
		got, err := readCommand(bufio.NewReader(bytes.NewReader(junk)))
		slow, slowErr := readCommand(bufio.NewReaderSize(iotest.OneByteReader(bytes.NewReader(junk)), 16))
		if !reflect.DeepEqual(got, slow) || (err == nil) != (slowErr == nil) {
			t.Fatalf("how it arrives matters: %q, %v and %q, %v", got, err, slow, slowErr)
		}
		if err != nil {
			return
		}
		if len(got) == 0 {
			t.Fatal("a command without a name")
		}
		var out bytes.Buffer
		w := bufio.NewWriter(&out)
		writeCommand(w, got...)
		w.Flush()
		if again, err := readCommand(bufio.NewReader(&out)); err != nil || !reflect.DeepEqual(got, again) {
			t.Fatalf("wrote %q, read %q, %v", got, again, err)
		}
	})
}

func FuzzReply(f *testing.F) {
	for _, s := range []string{"+OK\r\n", "-ERR x\r\n", ":-5\r\n", "$-1\r\n", "$2\r\nab\r\n", "*2\r\n*1\r\n:1\r\n$0\r\n\r\n", "*-1\r\n", "*9999999\r\n"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, junk []byte) {
		got, err := readReply(bufio.NewReader(bytes.NewReader(junk)))
		if err == nil {
			again, err := readReply(respReader(respWritten(t, got)))
			if err != nil || !reflect.DeepEqual(got, again) {
				t.Fatalf("wrote %#v, read %#v, %v", got, again, err)
			}
		}
		// And the other way round: any bytes can be sent, as every kind that carries them.
		if len(junk) > maxInline-10 {
			return
		}
		line := strings.NewReplacer("\r", " ", "\n", " ").Replace(string(junk))
		sent := []any{junk, string(junk), respError(junk), []any{junk, nil}}
		want := []any{append([]byte{}, junk...), line, respError(line), []any{append([]byte{}, junk...), nil}}
		if got, err := readReply(respReader(respWritten(t, sent))); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("sent %#v, got %#v, %v", sent, got, err)
		}
	})
}
