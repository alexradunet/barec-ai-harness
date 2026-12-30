// Words about text and errors that several parts share.
package main

import (
	"fmt"
	"strings"
)

func truncateMiddle(text string, limit int, fullPath string) string {
	chars := utf8Len(text)
	if limit <= 0 || chars <= limit {
		return text
	}
	head := limit / 2
	tail := limit - head
	headEnd, tailStart := utf8Offset(text, head), utf8Offset(text, chars-tail)
	var b strings.Builder
	b.WriteString(text[:headEnd])
	fmt.Fprintf(&b, "\n…[%d chars truncated", chars-head-tail)
	if fullPath != "" {
		fmt.Fprintf(&b, "; full output: %s", fullPath)
	}
	b.WriteString("]…\n")
	b.WriteString(text[tailStart:])
	return b.String()
}

// errorCode is the code or type an error body names; ok is false when it names none.
func errorCode(body string) (code string, ok bool) {
	data := jsonLoose(body)
	if !isObj(data) {
		return "", false
	}
	err := jobj(data, "error")
	switch e := err.(type) {
	case *Obj:
		if jgetTruthy(e, "code") {
			return jstrOk(e, "code")
		}
		return jstrOk(e, "type")
	case string:
		return e, true
	}
	return jstrOk(data, "code")
}

// squeeze is text with each run of whitespace as one space, cut to limit characters.
func squeeze(text string, limit int) string {
	var b strings.Builder
	space := false
	for i := range len(text) {
		c := text[i]
		if c == ' ' || c == '\n' || c == '\t' || c == '\r' {
			space = b.Len() > 0
			continue
		}
		if space {
			b.WriteByte(' ')
		}
		space = false
		b.WriteByte(c)
	}
	return utf8Clip(b.String(), limit)
}

// A gateway puts the service's whole error body inside its own message; the service's message says what is wrong.
func innermost(message string) string {
	if start := strings.IndexByte(message, '{'); start >= 0 {
		inner := jsonLoose(message[start:])
		if isObj(inner) || isArr(inner) {
			deeper := errorDetail(jsonDump(inner, 0))
			if deeper != "no details" && !strings.HasPrefix(deeper, "{") {
				return deeper
			}
		}
	}
	return squeeze(message, 400)
}

// errorDetail is what an error body says is wrong, in one line: the message of its JSON, the title of its HTML, or
// its text.
func errorDetail(body string) string {
	text := strStrip(body)
	data := jsonLoose(text)
	top := data
	if arr, ok := data.([]any); ok && len(arr) > 0 {
		top = arr[0]
	}
	if isObj(top) {
		inner := jobj(top, "error")
		if inner == nil {
			inner = top
		}
		switch e := inner.(type) {
		case string:
			return innermost(e)
		case *Obj:
			for _, key := range []string{"message", "detail", "error_description"} {
				if value, ok := jstrOk(e, key); ok && strStrip(value) != "" {
					return innermost(value)
				}
			}
		}
		if detail, ok := jstrOk(top, "detail"); ok {
			return innermost(detail)
		}
	}
	if open := ciFind(text, "<title>"); open >= 0 {
		if end := ciFind(text[open:], "</title>"); end >= 0 {
			return utf8Clip(strStrip(text[open+7:open+end]), 200)
		}
	}
	var plain strings.Builder
	tag := false
	for i := range len(text) {
		c := text[i]
		switch {
		case c == '<' && strings.IndexByte(text[i:], '>') >= 0:
			tag = true
			plain.WriteByte(' ')
		case c == '>' && tag:
			tag = false
		case !tag:
			plain.WriteByte(c)
		}
	}
	if out := squeeze(plain.String(), 400); out != "" {
		return out
	}
	return "no details"
}

func afterScheme(url string) string {
	if at := strings.Index(url, "://"); at >= 0 {
		return url[at+3:]
	}
	return url
}

func urlNetloc(url string) string {
	start := afterScheme(url)
	if end := strings.IndexAny(start, "/?#"); end >= 0 {
		return start[:end]
	}
	return start
}

// urlHost is the host of url, lowercased, without user, password and port.
func urlHost(url string) string {
	host := urlNetloc(url)
	if at := strings.LastIndexByte(host, '@'); at >= 0 {
		host = host[at+1:]
	}
	if strings.HasPrefix(host, "[") {
		host = host[1:]
		if end := strings.IndexByte(host, ']'); end >= 0 {
			host = host[:end]
		}
	} else if end := strings.IndexByte(host, ':'); end >= 0 {
		host = host[:end]
	}
	return strLower(host)
}
