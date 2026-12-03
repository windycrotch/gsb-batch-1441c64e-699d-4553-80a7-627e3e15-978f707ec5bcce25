package backup

import (
	"net/http"

	"github.com/kushal1o1/bunker/internal/model"
	"github.com/minio/minio-go/v7"
)

// NewS3StoreForTest lets tests reach a fake S3 over TLS with its own
// certificate. Only compiled into tests.
func NewS3StoreForTest(spec model.S3Spec, transport http.RoundTripper) (*S3Store, error) {
	return newS3Store(spec, transport)
}

// CoreForTest exposes the underlying minio client's Core API so tests can
// start and inspect incomplete multipart uploads against the fake S3.
func (s *S3Store) CoreForTest() minio.Core { return minio.Core{Client: s.client} }
