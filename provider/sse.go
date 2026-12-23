package provider

import (
	"bufio"
	"bytes"
	"io"
	"strings"
)

type sseEvent struct {
	Event string
	Data  string
}

type sseScanner struct {
	sc *bufio.Scanner
}

func newSSEScanner(r io.Reader) *sseScanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 8<<20)
	return &sseScanner{sc: sc}
}

func (s *sseScanner) Next() (sseEvent, error) {
	var ev sseEvent
	var dataLines []string
	for s.sc.Scan() {
		line := strings.TrimRight(s.sc.Text(), "\r")
		if line == "" {
			if len(dataLines) > 0 || ev.Event != "" {
				ev.Data = strings.Join(dataLines, "\n")
				return ev, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, val, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		val = strings.TrimPrefix(val, " ")
		switch field {
		case "event":
			ev.Event = val
		case "data":
			dataLines = append(dataLines, val)
		}
	}
	if err := s.sc.Err(); err != nil {
		return sseEvent{}, err
	}
	if len(dataLines) > 0 || ev.Event != "" {
		ev.Data = strings.Join(dataLines, "\n")
		return ev, nil
	}
	return sseEvent{}, io.EOF
}

func readErrorBody(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 8192))
	return strings.TrimSpace(string(bytes.TrimSpace(b)))
}
