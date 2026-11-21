package s3

import (
	"bufio"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
)

const maxChunkLine = 4096

func malformedChunks() error {
	return s3Error("InvalidRequest", http.StatusBadRequest, "The aws-chunked request body is malformed.")
}

func incompleteBody() error {
	return s3Error("IncompleteBody", http.StatusBadRequest, "You did not provide the number of bytes specified by the Content-Length HTTP header.")
}

// chunkedReader decodes an aws-chunked body: chunks of "<hex size>[;extensions]\r\n<data>\r\n",
// then a zero-size chunk, trailer lines, and a blank line. Chunk signatures are extensions,
// which are skipped: signatures are checked, when they are, before the body is read.
type chunkedReader struct {
	r       *bufio.Reader
	left    int64 // Bytes left in the current chunk.
	inChunk bool  // A chunk's data has started, so its closing CRLF is still to come.
	done    bool
	trailer map[string]string
	err     error
}

func newChunkedReader(r io.Reader) *chunkedReader {
	return &chunkedReader{r: bufio.NewReaderSize(r, maxChunkLine), trailer: map[string]string{}}
}

func (c *chunkedReader) line() (string, error) {
	line, err := c.r.ReadSlice('\n')
	switch {
	case errors.Is(err, bufio.ErrBufferFull):
		return "", malformedChunks()
	case errors.Is(err, io.EOF):
		return "", incompleteBody()
	case err != nil:
		return "", err
	}
	text, ok := strings.CutSuffix(string(line), "\r\n")
	if !ok {
		return "", malformedChunks()
	}
	return text, nil
}

// next reads the header of the next chunk, or the trailer after the last one.
func (c *chunkedReader) next() error {
	if c.inChunk {
		if text, err := c.line(); err != nil || text != "" {
			return errors.Join(err, malformedChunks())
		}
		c.inChunk = false
	}
	header, err := c.line()
	if err != nil {
		return err
	}
	sizeText, _, _ := strings.Cut(header, ";")
	size, err := strconv.ParseInt(sizeText, 16, 64)
	if err != nil || size < 0 {
		return malformedChunks()
	}
	if size > 0 {
		c.left, c.inChunk = size, true
		return nil
	}
	for {
		text, err := c.line()
		if err != nil {
			return err
		}
		if text == "" {
			c.done = true
			return nil
		}
		name, value, ok := strings.Cut(text, ":")
		if !ok {
			return malformedChunks()
		}
		c.trailer[strings.ToLower(strings.TrimSpace(name))] = strings.TrimSpace(value)
	}
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	for c.err == nil && c.left == 0 && !c.done {
		c.err = c.next()
	}
	switch {
	case c.err != nil:
		return 0, c.err
	case c.done:
		return 0, io.EOF
	}
	// Limited to the chunk, a read with nothing left ends the body early rather than returning
	// no bytes and no error, which would leave the caller waiting.
	n, err := (&io.LimitedReader{R: c.r, N: c.left}).Read(p)
	c.left -= int64(n)
	if errors.Is(err, io.EOF) {
		c.err = incompleteBody()
		return n, c.err
	}
	return n, err
}

// isChunked reports whether a request's body is aws-chunked.
func isChunked(h http.Header, contentEncoding string) bool {
	return strings.HasPrefix(h.Get("X-Amz-Content-Sha256"), "STREAMING-") || strings.Contains(contentEncoding, "aws-chunked")
}

// withoutChunked removes aws-chunked from a Content-Encoding, which describes the transfer
// rather than the object.
func withoutChunked(encoding string) string {
	var kept []string
	for part := range strings.SplitSeq(encoding, ",") {
		if part = strings.TrimSpace(part); part != "" && part != "aws-chunked" {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, ",")
}
