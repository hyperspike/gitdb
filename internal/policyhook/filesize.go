package policyhook

import (
	"context"
	"fmt"
)

// MaxBlobSize is a reference hook: it rejects a push that adds a blob larger than Limit
// bytes, naming the first such path. It reads only object headers, never content.
type MaxBlobSize struct {
	Limit int64
}

// Check implements Handler.
func (m MaxBlobSize) Check(_ context.Context, req *Request) ([]Rejection, error) {
	objs, err := req.NewObjects()
	if err != nil {
		return nil, err
	}
	for _, o := range objs {
		if o.Type == "blob" && o.Size > m.Limit {
			return []Rejection{{Message: fmt.Sprintf("%s is %d bytes, over the %d-byte limit", o.Path, o.Size, m.Limit)}}, nil
		}
	}
	return nil, nil
}
