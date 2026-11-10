package s3

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // BitTorrent identifies pieces by their SHA-1.
	"errors"
	"io"
	"path"
	"slices"
	"strconv"

	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

const (
	// torrentPieceLength is the size of the pieces a torrent describes.
	torrentPieceLength = 256 << 10
	// maxTorrentSize is the size an object must stay under to have a torrent.
	maxTorrentSize = 5 << 30
)

// GetObjectTorrent returns a BitTorrent metainfo file for an object's latest version. It
// describes the object's contents as one file, named after the key's last segment, in
// 256 KiB pieces. There's no tracker, so the file names none.
func (s *Service) GetObjectTorrent(ctx context.Context, in *gen.GetObjectTorrentRequest) (*gen.GetObjectTorrentOutput, error) {
	o, err := s.readable(ctx, in.Bucket, in.Key, "", in.ExpectedBucketOwner, "")
	if err != nil {
		return nil, err
	}
	switch {
	case o.size >= maxTorrentSize:
		return nil, invalidRequest("Torrents are only available for objects smaller than 5 GB.")
	case o.frozen(s.clock.Now()):
		return nil, gen.NewInvalidObjectStateError("The operation is not valid for the object's storage class")
	}
	if err := loadParts(ctx, s.db, &o); err != nil {
		return nil, err
	}
	pieces, err := s.pieceHashes(o)
	if err != nil {
		return nil, err
	}
	var w bytes.Buffer
	bencode(&w, map[string]any{"info": map[string]any{
		"length": o.size, "name": path.Base(o.key), "piece length": int64(torrentPieceLength), "pieces": string(pieces),
	}})
	return &gen.GetObjectTorrentOutput{Body: io.NopCloser(&w)}, nil
}

// pieceHashes reads an object's contents, returning the SHA-1 of each piece in turn.
func (s *Service) pieceHashes(o object) ([]byte, error) {
	r, err := s.open(o, byteRange{start: 0, end: o.size - 1})
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var pieces []byte
	buf := make([]byte, torrentPieceLength)
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			sum := sha1.Sum(buf[:n]) //nolint:gosec // See the import.
			pieces = append(pieces, sum[:]...)
		}
		switch {
		case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
			return pieces, nil
		case err != nil:
			return nil, err
		}
	}
}

// bencode writes a value in BitTorrent's encoding. Values are integers, strings and
// dictionaries, whose keys are written in order.
func bencode(w *bytes.Buffer, v any) {
	switch v := v.(type) {
	case int64:
		w.WriteString("i" + strconv.FormatInt(v, 10) + "e")
	case string:
		w.WriteString(strconv.Itoa(len(v)) + ":" + v)
	case map[string]any:
		w.WriteByte('d')
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			bencode(w, k)
			bencode(w, v[k])
		}
		w.WriteByte('e')
	}
}
