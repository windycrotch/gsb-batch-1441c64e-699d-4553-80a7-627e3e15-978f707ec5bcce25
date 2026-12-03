package confluence

import (
	"net/http"
	"sync"
	"time"

	"github.com/anacrolix/dht/v2"
	"github.com/anacrolix/log"
	"github.com/anacrolix/missinggo/v2/refclose"
	"github.com/anacrolix/squirrel"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

type Handler struct {
	Logger         *log.Logger
	TC             *torrent.Client
	TorrentGrace   time.Duration
	OnTorrentGrace func(t *torrent.Torrent)

	// Caching metainfos is worthwhile for Confluence because it provides a cache eviction
	// implemention by default. The torrent Client handles caching pieces, but doesn't cache the
	// infos. If the metainfo isn't provided each time a torrent is evicted, each new access of
	// torrent will have to wait to get the info again to be useful.

	// If non-nil, this is the directory to cache metainfos in.
	MetainfoCacheDir *string
	// A squirrel Cache to storage the metainfos. Supercedes the MetainfoCacheDir.
	MetainfoStorage *squirrel.Cache
	// Bring your own metainfo storage. Supercedes all alternatives.
	MetainfoStorageInterface MetainfoStorage

	// Called as soon as a new torrent is added, with the cached metainfo if it's found.
	OnNewTorrent func(newTorrent *torrent.Torrent, cachedMetainfo *metainfo.MetaInfo)
	DhtServers   []*dht.Server
	Storage      *storage.Client
	// Alter metainfos returned from upload handler. For example to add trackers, nodes, comments etc.
	ModifyUploadMetainfo func(mi *metainfo.MetaInfo)

	// DeleteTorrentData removes all piece data held for the given info hash from Storage. It is
	// invoked to roll back a failed or interrupted upload, so the next request for the same info
	// hash starts from a clean state. If it is nil, failed uploads fall back to marking each piece
	// not complete through the storage interface.
	DeleteTorrentData func(ih metainfo.Hash) error

	mux         http.ServeMux
	initOnce    sync.Once
	torrentRefs refclose.RefPool

	// uploadLocks serializes uploads that target the same info hash. Only one upload for a given
	// info hash can be in flight at a time, which together with the staging-then-commit flow in
	// the upload handler guarantees the externally visible metainfo and piece data always come
	// from the same successful upload, and can never be stitched together from two attempts.
	uploadLocksMu sync.Mutex
	uploadLocks   map[metainfo.Hash]*uploadLock
}

// uploadLock is held for the entire duration of an upload (including any rollback), so that
// concurrent uploads for the same info hash run one after another.
type uploadLock struct {
	mu   sync.Mutex
	refs int
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.init()
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) metainfoCacheDir() string {
	if h.MetainfoCacheDir == nil {
		return "torrents"
	}
	return *h.MetainfoCacheDir
}
