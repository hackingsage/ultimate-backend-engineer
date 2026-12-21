package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// ANCHOR: limits

const (
	maxArgs   = 64
	maxArg    = 1 << 20        // one argument, and so one value
	maxFrame  = maxArg + 4<<10 // a whole command or reply: the largest value, its key, and the lengths
	maxInline = 4 << 10        // a line that has no length in front of it
	maxHeader = 32             // the line that says how long something is
	maxDepth  = 8              // arrays in arrays
	readAhead = 4 << 10        // what we set aside for bytes that were only announced
)

// ANCHOR_END: limits

var (
	errTooLarge = errors.New("protocol: too large")
	errBadFrame = errors.New("protocol: malformed")
	errBrowser  = errors.New("protocol: this is HTTP, probably a web page that attacks its visitor")
)

// respError is an error that the server answered with, such as "ERR unknown command".
type respError string

func (e respError) Error() string { return string(e) }

// ANCHOR: frame

// frame reads one command or one reply, and counts what's still allowed.
type frame struct {
	r    *bufio.Reader
	left int
}

// line reads up to the next newline, which it leaves on. The result is only valid until the next read.
func (f *frame) line(most int) ([]byte, error) {
	line, err := f.r.ReadSlice('\n')
	if err == bufio.ErrBufferFull { // rare: the line is longer than the reader's buffer
		line = bytes.Clone(line)
		for err == bufio.ErrBufferFull && len(line) <= most {
			var more []byte
			more, err = f.r.ReadSlice('\n')
			line = append(line, more...)
		}
	}
	f.left -= len(line)
	switch {
	case len(line) > most || f.left < 0:
		return nil, errTooLarge
	case err == io.EOF && len(line) > 0:
		return nil, io.ErrUnexpectedEOF
	}
	return line, err
}

// header reads a line such as "$5\r\n", and returns its kind and the rest.
func (f *frame) header(most int) (kind byte, rest []byte, err error) {
	line, err := f.line(most)
	if err != nil {
		return 0, nil, err
	}
	line, ok := bytes.CutSuffix(line, []byte("\r\n"))
	if !ok || len(line) == 0 || bytes.IndexByte(line, '\r') >= 0 {
		return 0, nil, errBadFrame
	}
	return line[0], line[1:], nil
}

// ANCHOR_END: frame

// ANCHOR: bulk

// bulk reads n bytes and the line end after them. The sender only claims that there are n. If we believed it,
// a thousand clients could take a gigabyte with a few bytes each. So we start small, and double what we set
// aside only when it's full.
func (f *frame) bulk(n int) ([]byte, error) {
	if n > maxArg || n+2 > f.left {
		return nil, errTooLarge
	}
	f.left -= n + 2
	data := make([]byte, 0, min(n, readAhead))
	for len(data) < n {
		have := len(data)
		if have == cap(data) {
			data = append(make([]byte, 0, min(n, 2*have)), data...)
		}
		data = data[:cap(data)]
		if _, err := io.ReadFull(f.r, data[have:]); err != nil {
			return nil, err
		}
	}
	var end [2]byte
	if _, err := io.ReadFull(f.r, end[:]); err != nil {
		return nil, err
	}
	if end != [2]byte{'\r', '\n'} {
		return nil, errBadFrame
	}
	return data, nil
}

// ANCHOR_END: bulk

// length understands only digits, and not the signs that strconv.Atoi would accept.
func length(digits []byte) (int, error) {
	n, err := strconv.ParseUint(string(digits), 10, 31)
	if err != nil {
		return 0, errBadFrame
	}
	return int(n), nil
}

// ANCHOR: read_command

// readCommand returns the next command, which has at least one argument. io.EOF means that the client left
// between two commands. After any error, nobody knows where the next command starts, so the caller must
// close the connection.
func readCommand(r *bufio.Reader) ([][]byte, error) {
	first, err := r.Peek(1)
	if err != nil {
		return nil, err
	}
	if first[0] != '*' {
		return readInline(r)
	}
	args, err := readArray(r)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return args, err
}

func readArray(r *bufio.Reader) ([][]byte, error) {
	f := &frame{r, maxFrame}
	_, digits, err := f.header(maxHeader)
	if err != nil {
		return nil, err
	}
	count, err := length(digits)
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, errBadFrame
	}
	if count > maxArgs {
		return nil, errTooLarge
	}
	args := make([][]byte, count)
	for i := range args {
		kind, digits, err := f.header(maxHeader)
		if err != nil {
			return nil, err
		}
		if kind != '$' {
			return nil, errBadFrame
		}
		n, err := length(digits)
		if err != nil {
			return nil, err
		}
		if args[i], err = f.bulk(n); err != nil {
			return nil, err
		}
	}
	return args, nil
}

// ANCHOR_END: read_command

// ANCHOR: inline

// readInline reads a command that a person typed into telnet, and skips empty lines.
//
// shortcut: no quotes, so an argument can't contain a space. Programs send arrays.
func readInline(r *bufio.Reader) ([][]byte, error) {
	for {
		f := &frame{r, maxInline}
		line, err := f.line(maxInline)
		if err != nil {
			return nil, err
		}
		args := bytes.Fields(bytes.Clone(line)) // the line is in the reader's buffer, which will be overwritten
		switch {
		case len(args) == 0:
			continue
		case len(args) > maxArgs:
			return nil, errTooLarge
		// Any web page can make its visitor's browser send a request to a port on the visitor's own machine.
		// The body would be our commands. But the browser always sends these lines first.
		case bytes.EqualFold(args[0], []byte("POST")), bytes.EqualFold(args[0], []byte("Host:")):
			return nil, errBrowser
		}
		return args, nil
	}
}

// ANCHOR_END: inline

// ANCHOR: write_reply

// oneLine keeps text from ending its own line. What came after would look like the next reply.
var oneLine = strings.NewReplacer("\r", " ", "\n", " ")

// writeReply writes nil, a string (short text such as OK), a respError, an int64, a []byte (any data) or a
// []any with more of these. It doesn't flush: that's for the caller to do once no more commands are waiting.
func writeReply(w *bufio.Writer, v any) error {
	// A bufio.Writer remembers its first error and returns it from then on, so checking the last is enough.
	switch v := v.(type) {
	case nil:
		_, err := w.WriteString("$-1\r\n")
		return err
	case string:
		return writeLine(w, '+', oneLine.Replace(v))
	case respError:
		return writeLine(w, '-', oneLine.Replace(string(v)))
	case int64:
		return writeLine(w, ':', strconv.FormatInt(v, 10))
	case []byte:
		return writeBulk(w, v)
	case []any:
		err := writeLine(w, '*', strconv.Itoa(len(v)))
		for _, item := range v {
			if err != nil {
				return err // also for a type that we can't send
			}
			err = writeReply(w, item)
		}
		return err
	default:
		return fmt.Errorf("protocol: can't send a %T", v)
	}
}

func writeLine(w *bufio.Writer, kind byte, text string) error {
	w.WriteByte(kind)
	w.WriteString(text)
	_, err := w.WriteString("\r\n")
	return err
}

func writeBulk(w *bufio.Writer, data []byte) error {
	writeLine(w, '$', strconv.Itoa(len(data)))
	w.Write(data)
	_, err := w.WriteString("\r\n")
	return err
}

// ANCHOR_END: write_reply

// ANCHOR: client_side

// writeCommand doesn't flush, so that several commands can travel together.
func writeCommand(w *bufio.Writer, args ...[]byte) error {
	err := writeLine(w, '*', strconv.Itoa(len(args)))
	for _, arg := range args {
		err = writeBulk(w, arg)
	}
	return err
}

// readReply returns what writeReply was given. An error that the server answered with is a value, of type
// respError. A Go error means that the connection is of no more use.
func readReply(r *bufio.Reader) (any, error) {
	if _, err := r.Peek(1); err != nil {
		return nil, err
	}
	v, err := readValue(&frame{r, maxFrame}, 0)
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return v, err
}

func readValue(f *frame, depth int) (any, error) {
	if depth > maxDepth {
		return nil, errTooLarge
	}
	kind, rest, err := f.header(maxInline)
	if err != nil {
		return nil, err
	}
	switch kind {
	case '+':
		return string(rest), nil
	case '-':
		return respError(rest), nil
	case ':':
		n, err := strconv.ParseInt(string(rest), 10, 64)
		if err != nil {
			return nil, errBadFrame
		}
		return n, nil
	case '$', '*':
		if string(rest) == "-1" {
			return nil, nil
		}
		n, err := length(rest)
		if err != nil {
			return nil, err
		}
		if kind == '$' {
			return f.bulk(n)
		}
		items := []any{} // not make(n): n is only a claim here too
		for range n {
			item, err := readValue(f, depth+1)
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
		return items, nil
	}
	return nil, errBadFrame
}

// ANCHOR_END: client_side
