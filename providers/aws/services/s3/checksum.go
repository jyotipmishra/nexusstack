package s3

import (
	"context"
	"crypto/md5"  //nolint:gosec // S3's API specifies MD5 for Content-MD5 and ETags.
	"crypto/sha1" //nolint:gosec // S3's API offers SHA-1 as a checksum.
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"net/http"
	"strings"

	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
)

// defaultChecksum is the checksum S3 adds to an upload that doesn't name one.
const defaultChecksum = "CRC64NVME"

// crc64NVME is the CRC-64/NVME table, in the reversed form hash/crc64 expects.
var crc64NVME = crc64.MakeTable(0x9a6c9329ac4bc9b5)

// checksums are the algorithms S3 supports, by the name its headers use.
var checksums = map[string]func() hash.Hash{
	"CRC32":     func() hash.Hash { return crc32.NewIEEE() },
	"CRC32C":    func() hash.Hash { return crc32.New(crc32.MakeTable(crc32.Castagnoli)) },
	"CRC64NVME": func() hash.Hash { return crc64.New(crc64NVME) },
	"SHA1":      sha1.New,
	"SHA256":    sha256.New,
	"MD5":       md5.New,
	"SHA512":    sha512.New,
}

// unsupportedChecksums are newer algorithms the standard library doesn't provide.
var unsupportedChecksums = []string{"XXHASH64", "XXHASH3", "XXHASH128"}

func checksumHeader(algorithm string) string {
	return "x-amz-checksum-" + strings.ToLower(algorithm)
}

func badDigest(algorithm string) error {
	return s3Error("BadDigest", http.StatusBadRequest, "The "+algorithm+" you specified did not match the calculated checksum.")
}

func invalidChecksum(message string) error {
	return s3Error("InvalidRequest", http.StatusBadRequest, message)
}

// checksumValues are the checksum members of an upload request, by algorithm.
type checksumValues map[string]string

// expectedChecksum works out which checksum an upload must match, from its headers, its
// declared algorithm and its trailer. The value is empty when it's sent in the trailer or
// not sent at all, so it's computed instead.
type expectedChecksum struct {
	algorithm string
	value     string
	trailer   bool
}

func chooseChecksum(declared string, values checksumValues, trailer, fallback string) (expectedChecksum, error) {
	var c expectedChecksum
	for _, name := range unsupportedChecksums {
		if declared == name || values[name] != "" {
			return c, awserr.Unsupported("The " + name + " checksum")
		}
	}
	for name, value := range values {
		if value == "" {
			continue
		}
		if c.algorithm != "" {
			return c, invalidChecksum("Expecting a single x-amz-checksum- header. Multiple checksum Types are not allowed.")
		}
		c.algorithm, c.value = name, value
	}
	if trailer != "" {
		name, ok := strings.CutPrefix(strings.ToLower(trailer), "x-amz-checksum-")
		name = strings.ToUpper(name)
		if _, known := checksums[name]; !ok || !known {
			return c, invalidChecksum("The value specified in the x-amz-trailer header is not supported")
		}
		if c.algorithm != "" && c.algorithm != name {
			return c, invalidChecksum("Expecting a single x-amz-checksum- header. Multiple checksum Types are not allowed.")
		}
		c.algorithm, c.trailer = name, true
	}
	declared = strings.ToUpper(declared)
	switch {
	case declared != "" && checksums[declared] == nil:
		return c, invalidChecksum("Checksum algorithm provided is unsupported. Please try again with any of the valid types: [CRC32, CRC32C, CRC64NVME, SHA1, SHA256]")
	case declared != "" && c.algorithm != "" && declared != c.algorithm:
		return c, invalidChecksum("Value for x-amz-sdk-checksum-algorithm header is invalid.")
	case declared != "":
		c.algorithm = declared
	case c.algorithm == "":
		c.algorithm = fallback
	}
	return c, nil
}

func encodeSum(h hash.Hash) string { return base64.StdEncoding.EncodeToString(h.Sum(nil)) }

// checkContentMD5 validates a Content-MD5 header's form, returning the digest it names.
func checkContentMD5(header string) (string, error) {
	if header == "" {
		return "", nil
	}
	sum, err := base64.StdEncoding.DecodeString(header)
	if err != nil || len(sum) != md5.Size {
		return "", s3Error("InvalidDigest", http.StatusBadRequest, "The Content-MD5 you specified was invalid.")
	}
	return header, nil
}

// requireChecksum fails a request that S3 requires to carry an integrity check: Content-MD5,
// a checksum header or a checksum trailer.
func requireChecksum(ctx context.Context, algorithm string) error {
	headers := requestHeaders(ctx)
	// A streamed upload can send its checksum as a trailer, which x-amz-trailer announces.
	ok := headers.Get("Content-MD5") != "" || algorithm != "" || strings.HasPrefix(strings.ToLower(headers.Get("X-Amz-Trailer")), "x-amz-checksum-")
	for name := range headers {
		ok = ok || strings.HasPrefix(strings.ToLower(name), "x-amz-checksum-")
	}
	if !ok {
		return invalidRequest("Missing required header for this request: Content-MD5")
	}
	return nil
}
