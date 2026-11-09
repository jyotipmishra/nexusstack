package s3

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
	gen "github.com/jyotipmishra/nexusstack/providers/aws/services/s3/api"
)

var objectAttributes = []string{"ETag", "Checksum", "ObjectParts", "StorageClass", "ObjectSize"}

// maxAttributeParts is the most parts GetObjectAttributes lists at once.
const maxAttributeParts = 1000

// GetObjectAttributes returns the attributes of a version that the request asks for.
func (s *Service) GetObjectAttributes(ctx context.Context, in *gen.GetObjectAttributesRequest) (*gen.GetObjectAttributesOutput, error) {
	var wanted []string
	for _, a := range in.ObjectAttributes {
		for _, name := range strings.Split(a, ",") {
			wanted = append(wanted, strings.TrimSpace(name))
		}
	}
	limit, marker := int32(maxAttributeParts), int32(0)
	if in.MaxParts != nil {
		limit = min(max(*in.MaxParts, 0), maxAttributeParts)
	}
	if in.PartNumberMarker != "" {
		n, err := strconv.ParseInt(in.PartNumberMarker, 10, 32)
		if err != nil || n < 0 {
			return nil, invalidArgument("Invalid part number marker")
		}
		marker = int32(n)
	}
	switch {
	case len(wanted) == 0 || slices.ContainsFunc(wanted, func(a string) bool { return !slices.Contains(objectAttributes, a) }):
		return nil, invalidArgument("Invalid attribute name specified.")
	case in.SSECustomerAlgorithm != "" || in.SSECustomerKey != "":
		return nil, awserr.Unsupported("Server-side encryption with customer keys")
	}
	o, err := s.readable(ctx, in.Bucket, in.Key, in.VersionId, in.ExpectedBucketOwner, "")
	if err != nil {
		return nil, err
	}
	out := &gen.GetObjectAttributesOutput{LastModified: o.lastModified(), VersionId: o.reported}
	for _, a := range wanted {
		switch a {
		case "ETag":
			out.ETag = o.etag
		case "StorageClass":
			out.StorageClass = o.storageClass
		case "ObjectSize":
			size := o.size
			out.ObjectSize = &size
		case "Checksum":
			if o.checksumAlgorithm != "" {
				out.Checksum = &gen.Checksum{ChecksumType: o.checksumType}
				c := out.Checksum
				setChecksum(&c.ChecksumCRC32, &c.ChecksumCRC32C, &c.ChecksumCRC64NVME, &c.ChecksumSHA1, &c.ChecksumSHA256, &c.ChecksumMD5, &c.ChecksumSHA512, o)
			}
		case "ObjectParts":
			if o.partCount > 0 {
				if err := loadParts(ctx, s.db, &o); err != nil {
					return nil, err
				}
				out.ObjectParts = objectParts(o, marker, limit)
			}
		}
	}
	return out, nil
}

// objectParts lists a multipart object's parts after the marker, up to the limit.
func objectParts(o object, marker, limit int32) *gen.GetObjectAttributesParts {
	total := int32(len(o.parts))
	out := &gen.GetObjectAttributesParts{TotalPartsCount: &total, MaxParts: &limit, PartNumberMarker: strconv.Itoa(int(marker))}
	truncated := false
	for _, p := range o.parts {
		if p.number <= marker {
			continue
		}
		if int32(len(out.Parts)) == limit {
			truncated = true
			break
		}
		n, size := p.number, p.size
		part := gen.ObjectPart{PartNumber: &n, Size: &size}
		// A composite checksum is made of the parts' own checksums, which S3 lists.
		if o.checksumType == checksumComposite {
			withSum := object{checksumAlgorithm: o.checksumAlgorithm, checksum: p.checksum}
			setChecksum(&part.ChecksumCRC32, &part.ChecksumCRC32C, &part.ChecksumCRC64NVME, &part.ChecksumSHA1, &part.ChecksumSHA256, &part.ChecksumMD5,
				&part.ChecksumSHA512, withSum)
		}
		out.Parts = append(out.Parts, part)
		out.NextPartNumberMarker = strconv.Itoa(int(n))
	}
	out.IsTruncated = &truncated
	return out
}
