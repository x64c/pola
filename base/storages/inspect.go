package storages

import (
	"context"
	"net/http"
)

// inspectLen is how many leading bytes InspectContentType looks at: all that
// its detector considers.
const inspectLen = 512

// InspectContentType looks at the object's leading bytes and answers the
// content type they appear to be.
//
// This is a guess from the content, best effort, and a different thing from
// the type label a storage may hold for the object (StoredMeta): nothing
// stored is consulted here, and the two can disagree.
//
// The detector is the standard MIME-sniffing algorithm, as implemented by
// net/http.DetectContentType. It always answers a valid type:
// "application/octet-stream" when the bytes tell it nothing more specific,
// and "text/plain; charset=utf-8" for an empty object. It is one function for
// every storage, so the same content gets the same answer wherever it is kept.
// To apply another detector, read the bytes with LeadingBytes.
//
// The error is LeadingBytes': ErrNotSupported from a storage that cannot read
// just a part of an object, ErrNotFound if there is no object at path.
func InspectContentType(ctx context.Context, s Storage, path string) (string, error) {
	lead, err := s.LeadingBytes(ctx, path, inspectLen)
	if err != nil {
		return "", err
	}
	return http.DetectContentType(lead), nil
}
