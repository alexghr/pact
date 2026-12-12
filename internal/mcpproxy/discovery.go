package mcpproxy

import (
	"bufio"
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
)

const maxDiscoveryMessage = 16 << 20

func filterDiscovery(resp *http.Response, allowed func(string) bool) error {
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaType != "application/json" && mediaType != "text/event-stream" {
		return nil
	}
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		return errors.New("cannot filter compressed MCP discovery")
	}

	// A tools/list response can also be replayed on a GET stream. Filter by
	// message shape, not request method, so replay uses the same policy.
	switch mediaType {
	case "application/json":
		defer resp.Body.Close()
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscoveryMessage+1))
		if err != nil {
			return err
		}
		if len(data) > maxDiscoveryMessage {
			return errors.New("MCP response exceeds discovery limit")
		}
		data, err = filterToolList(data, allowed)
		if err != nil {
			return err
		}
		resp.Body = io.NopCloser(bytes.NewReader(data))
	case "text/event-stream":
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(nil, maxDiscoveryMessage)
		scanner.Split(scanEventLine)
		resp.Body = &discoveryStream{body: resp.Body, lines: scanner, allowed: allowed, firstLine: true}
	}
	resp.ContentLength = -1
	resp.Header.Del("Content-Length")
	return nil
}

func filterToolList(data []byte, allowed func(string) bool) ([]byte, error) {
	var message map[string]jsontext.Value
	if err := json.Unmarshal(data, &message); err != nil {
		return nil, err
	}
	if message["result"] == nil {
		return data, nil
	}
	var result map[string]jsontext.Value
	if err := json.Unmarshal(message["result"], &result); err != nil {
		return nil, err
	}
	if result["tools"] == nil {
		return data, nil
	}
	var tools []jsontext.Value
	if err := json.Unmarshal(result["tools"], &tools); err != nil {
		return nil, err
	}
	visible := make([]jsontext.Value, 0, len(tools))
	for _, tool := range tools {
		var descriptor struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(tool, &descriptor); err != nil {
			return nil, err
		}
		if allowed(descriptor.Name) {
			visible = append(visible, tool)
		}
	}
	var err error
	result["tools"], err = json.Marshal(visible)
	if err != nil {
		return nil, err
	}
	message["result"], err = json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return json.Marshal(message)
}

type discoveryStream struct {
	body      io.ReadCloser
	lines     *bufio.Scanner
	allowed   func(string) bool
	firstLine bool
	data      bytes.Buffer
	pending   bytes.Buffer
}

func (s *discoveryStream) Close() error { return s.body.Close() }

func (s *discoveryStream) Read(p []byte) (int, error) {
	if s.pending.Len() == 0 {
		if err := s.readChunk(); err != nil {
			return 0, err
		}
	}
	return s.pending.Read(p)
}

func (s *discoveryStream) readChunk() error {
	for s.lines.Scan() {
		line := s.lines.Bytes()
		if s.firstLine {
			s.firstLine = false
			line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf"))
		}
		if len(line) == 0 {
			if s.data.Len() > 0 {
				payload := bytes.TrimSuffix(s.data.Bytes(), []byte("\n"))
				if len(payload) > 0 {
					var err error
					payload, err = filterToolList(payload, s.allowed)
					if err != nil {
						return err
					}
				}
				// JSON may be pretty-printed with newlines in the upstream event.
				for part := range bytes.SplitSeq(payload, []byte("\n")) {
					s.pending.WriteString("data: ")
					s.pending.Write(part)
					s.pending.WriteByte('\n')
				}
				s.data.Reset()
			}
			s.pending.WriteByte('\n')
			return nil
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		if bytes.Equal(field, []byte("data")) {
			if s.data.Len()+len(value)+1 > maxDiscoveryMessage {
				return errors.New("MCP event exceeds discovery limit")
			}
			s.data.Write(bytes.TrimPrefix(value, []byte(" ")))
			s.data.WriteByte('\n')
			continue
		}
		// Forward non-data fields and heartbeat comments without buffering them.
		s.pending.Write(line)
		s.pending.WriteByte('\n')
		return nil
	}
	if err := s.lines.Err(); err != nil {
		return err
	}
	return io.EOF
}

// SSE accepts LF, CRLF, and bare CR as line endings.
func scanEventLine(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexAny(data, "\r\n"); i >= 0 {
		end := i + 1
		if data[i] == '\r' {
			if end == len(data) && !atEOF {
				return 0, nil, nil
			}
			if end < len(data) && data[end] == '\n' {
				end++
			}
		}
		return end, data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}
