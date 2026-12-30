// Server-sent events: (event, data) pairs from a byte stream, however the bytes are cut into chunks.
package main

import (
	"bytes"
	"strings"
)

// maxAnswerBytes is the most of an answer that is held as one piece: a whole body, or one event of a stream. Far
// above any real reply, and low enough that a server sending without end stops the transfer, not barec for lack of
// memory.
const maxAnswerBytes = 32 << 20

type sseParser struct {
	line, data []byte
	event      string
	cb         func(event, data string)
}

func (p *sseParser) dispatch() {
	if len(p.data) > 0 {
		p.cb(p.event, string(p.data[:len(p.data)-1])) // without the newline after the last data line
	}
	p.data = p.data[:0]
	p.event = ""
}

func (p *sseParser) takeLine() {
	line := string(bytes.TrimSuffix(p.line, []byte("\r")))
	p.line = p.line[:0]
	if line == "" {
		p.dispatch()
		return
	}
	if line[0] == ':' {
		return
	}
	field, value, _ := strings.Cut(line, ":")
	value = strings.TrimPrefix(value, " ")
	switch field {
	case "event":
		p.event = value
	case "data":
		p.data = append(append(p.data, value...), '\n')
	}
}

// feed returns false when one event passes maxAnswerBytes: the rest is not to be fed.
func (p *sseParser) feed(data []byte) bool {
	for len(data) > 0 {
		nl := bytes.IndexByte(data, '\n')
		part := len(data)
		if nl >= 0 {
			part = nl
		}
		if len(p.line)+len(p.data)+part > maxAnswerBytes {
			return false
		}
		p.line = append(p.line, data[:part]...)
		if nl < 0 {
			break
		}
		p.takeLine()
		data = data[part+1:]
	}
	return true
}

func (p *sseParser) finish() {
	if len(p.line) > 0 {
		p.takeLine()
	}
	p.dispatch()
}
