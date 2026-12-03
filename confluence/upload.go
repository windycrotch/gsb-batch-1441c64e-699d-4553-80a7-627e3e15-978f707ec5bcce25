package confluence

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/anacrolix/log"
	"github.com/anacrolix/missinggo/v2/httptoo"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

// lockUpload acquires the per-info-hash upload lock. The returned release function must be called
// when the upload (including any rollback) is finished. While the lock is held, no other upload for
// the same info hash can run, but ordinary read requests are unaffected.
func (h *Handler) lockUpload(ih metainfo.Hash) (release func()) {
	h.uploadLocksMu.Lock()
	if h.uploadLocks == nil {
		h.uploadLocks = make(map[metainfo.Hash]*uploadLock)
	}
	ul, ok := h.uploadLocks[ih]
	if !ok {
		ul = &uploadLock{}
		h.uploadLocks[ih] = ul
	}
	ul.refs++
	h.uploadLocksMu.Unlock()

	ul.mu.Lock()
	return func() {
		ul.mu.Unlock()
		h.uploadLocksMu.Lock()
		ul.refs--
		if ul.refs == 0 {
			delete(h.uploadLocks, ih)
		}
		h.uploadLocksMu.Unlock()
	}
}

// uploadRequest is everything the upload pipeline needs to turn a multipart upload into a
// committed, externally visible torrent.
type uploadRequest struct {
	ctx      context.Context
	name     string
	files    []*multipart.FileHeader
	stripTop bool
}

// runUpload drives the recoverable upload pipeline:
//
//  1. Parse the multipart form and derive the info dictionary.
//  2. Hash the pieces while staging every piece in a private temp directory.
//  3. Only after every piece has been staged successfully, commit them into the configured
//     storage in one pass; a failure here rolls the pieces back.
//  4. Only after the piece commit has succeeded, publish the metainfo (cache and the running
//     torrent client), making the upload visible to the read paths.
//
// Any error, including cancellation of the request context, causes everything written by this
// attempt to be removed. The returned error is nil only when the whole chain completed.
func (h *Handler) runUpload(w http.ResponseWriter, r *http.Request) error {
	up, err := parseUploadRequest(w, r)
	if err != nil {
		return err
	}
	// The request can be abandoned by the client at any moment. Everything below must honour that
	// and roll back rather than leaving partial pieces or a half-written metainfo behind.
	up.ctx = r.Context()

	info, err := buildUploadInfo(up)
	if err != nil {
		return err
	}

	// Stage every piece in a private temp directory and compute the piece hashes. Staging touches
	// only this request's own temp directory, so it needs no cross-request coordination and cannot
	// interfere with other uploads. The info dictionary (including its hashes) only exists once
	// this succeeds, so the metainfo cannot be built or published before the pieces are known good.
	staging, err := h.stageUploadPieces(up, &info)
	if err != nil {
		return err
	}
	// The staging files and directory must never survive the request, whether the commit succeeded
	// or not. Closing the files first also matters on Windows, where open handles block removal.
	defer func() {
		staging.close()
		os.RemoveAll(staging.dir)
	}()

	mi := metainfo.MetaInfo{
		InfoBytes:    bencode.MustMarshal(info),
		CreatedBy:    "anacrolix/confluence upload",
		CreationDate: time.Now().Unix(),
	}
	ih := mi.HashInfoBytes()

	// Now that the info hash is known, serialize the commit and publish against any other upload of
	// the same content. This is the section that touches shared storage and the metainfo cache.
	release := h.lockUpload(ih)
	defer release()

	if err := h.commitUploadPieces(up.ctx, &info, ih, staging); err != nil {
		h.rollbackUploadPieces(ih, &info)
		return err
	}

	// All pieces are durably stored. Publishing is the point of no return: from here on the read
	// paths see metainfo and pieces that belong to the same successful upload.
	if err := h.publishUploadMetainfo(ih, &mi); err != nil {
		h.rollbackUploadPieces(ih, &info)
		return err
	}

	if f := h.ModifyUploadMetainfo; f != nil {
		f(&mi)
	}
	w.Header().Set("Content-Type", "application/x-bittorrent")
	return mi.Write(w)
}

// parseUploadRequest parses the multipart form into an uploadRequest. It never writes any piece or
// metainfo data, so a malformed request has nothing to clean up.
func parseUploadRequest(w http.ResponseWriter, r *http.Request) (*uploadRequest, error) {
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		return nil, fmt.Errorf("parsing multipart form: %w", err)
	}
	names := r.MultipartForm.Value["name"]
	if len(names) == 0 || names[0] == "" {
		return nil, errors.New("missing required form field \"name\"")
	}
	up := &uploadRequest{
		name:     names[0],
		files:    r.MultipartForm.File["files"],
		stripTop: len(r.MultipartForm.Value["strip-top-directory"]) > 0,
	}
	if len(up.files) == 0 {
		return nil, errors.New("no files were included in the upload")
	}
	return up, nil
}

// buildUploadInfo derives the info dictionary from the uploaded files, validating each file's
// Content-Disposition along the way. No hashing happens here yet.
func buildUploadInfo(up *uploadRequest) (info metainfo.Info, err error) {
	info.Name = up.name
	for _, fh := range up.files {
		_, params, err := mime.ParseMediaType(fh.Header.Get("Content-Disposition"))
		if err != nil {
			return info, fmt.Errorf("parsing file content-disposition: %w", err)
		}
		filename, ok := params["filename"]
		if !ok {
			return info, errors.New("missing filename in Content-Disposition")
		}
		// Can't use multipart.FileHeader.Filename because it's stripped of directory components.
		path := strings.Split(filename, "/")
		// Raw HTML directory file uploads don't support mixing files and directories with a single
		// chooser. So if you need to select everything inside a directory, you have to upload the
		// parent directory itself. This option strips that top-level directory name.
		if len(path) > 1 && up.stripTop {
			path = path[1:]
		}
		info.Files = append(info.Files, metainfo.FileInfo{
			Length:   fh.Size,
			Path:     path,
			PathUtf8: path,
		})
	}
	info.PieceLength = metainfo.ChoosePieceLength(info.TotalLength())
	return info, nil
}

// stagedUpload holds the per-upload private staging state. Each piece is written to its own file,
// so a failed or interrupted attempt can be discarded simply by removing the directory: nothing
// ever touches the real storage until the commit.
type stagedUpload struct {
	dir        string
	pieceFiles []*os.File
}

// stageUploadPieces splits the upload into pieces in a private staging directory and hashes each
// staged piece. Nothing is written to the real storage here, so a failure or a cancelled request
// only has to discard the staging directory. The piece boundaries are exactly the ones the info
// dictionary describes, so the staged files map 1:1 onto storage pieces.
func (h *Handler) stageUploadPieces(up *uploadRequest, info *metainfo.Info) (_ *stagedUpload, err error) {
	dir, err := os.MkdirTemp("", "confluence-upload-")
	if err != nil {
		return nil, fmt.Errorf("creating staging directory: %w", err)
	}
	staging := &stagedUpload{dir: dir}
	// On any error below the staging directory is removed. The successful path takes ownership of
	// the directory and removes it after the commit.
	defer func() {
		if err != nil {
			staging.close()
			os.RemoveAll(dir)
		}
	}()

	r, w := io.Pipe()
	copyDone := make(chan error, 1)
	go func() {
		copyErr := writeMultipartFiles(w, up.files)
		copyDone <- copyErr
		_ = w.CloseWithError(copyErr)
	}()

	buf := make([]byte, info.PieceLength)
	var totalRead int64
	for pieceIndex := 0; ; pieceIndex++ {
		if err := up.ctx.Err(); err != nil {
			_ = r.Close()
			<-copyDone
			return nil, fmt.Errorf("upload cancelled while staging piece %d: %w", pieceIndex, err)
		}
		numRead, readErr := io.ReadFull(r, buf)
		if numRead > 0 {
			pf, perr := os.CreateTemp(staging.dir, fmt.Sprintf("piece-%d-*", pieceIndex))
			if perr != nil {
				_ = r.Close()
				<-copyDone
				return nil, fmt.Errorf("creating staging file for piece %d: %w", pieceIndex, perr)
			}
			if _, werr := pf.Write(buf[:numRead]); werr != nil {
				pf.Close()
				_ = r.Close()
				<-copyDone
				return nil, fmt.Errorf("staging piece %d: %w", pieceIndex, werr)
			}
			if ferr := pf.Sync(); ferr != nil {
				pf.Close()
				_ = r.Close()
				<-copyDone
				return nil, fmt.Errorf("syncing staged piece %d: %w", pieceIndex, ferr)
			}
			staging.pieceFiles = append(staging.pieceFiles, pf)
			totalRead += int64(numRead)
		}
		switch readErr {
		case nil:
		case io.EOF:
			_ = r.Close()
			if copyErr := <-copyDone; copyErr != nil {
				return nil, fmt.Errorf("reading upload files for staging: %w", copyErr)
			}
			if totalRead != info.TotalLength() {
				return nil, fmt.Errorf(
					"staged %d bytes but info declares %d bytes; the upload was truncated or changed",
					totalRead, info.TotalLength())
			}
			if len(staging.pieceFiles) == 0 {
				return nil, errors.New("upload contains no pieces (empty data)")
			}
			// Hash from the staged data. This cannot block on the request and cannot be interrupted
			// halfway, so info.Pieces is either fully populated or this function returns an error.
			pieces, err := hashStagedPieces(staging, info.PieceLength)
			if err != nil {
				return nil, err
			}
			info.Pieces = pieces
			return staging, nil
		case io.ErrUnexpectedEOF:
			// The final piece is allowed to be shorter than PieceLength; keep reading to drain EOF.
		default:
			_ = r.Close()
			<-copyDone
			return nil, fmt.Errorf("reading piece %d from upload: %w", pieceIndex, readErr)
		}
	}
}

// hashStagedPieces computes the BEP 3 piece hashes from the staged piece files, equivalent to
// metainfo.GeneratePieces over the concatenated upload data.
func hashStagedPieces(staging *stagedUpload, pieceLength int64) ([]byte, error) {
	var hashes []byte
	for pieceIndex, pf := range staging.pieceFiles {
		if _, err := pf.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("rewinding staged piece %d for hashing: %w", pieceIndex, err)
		}
		h := sha1.New()
		n, err := io.CopyN(h, pf, pieceLength)
		if err != nil && err != io.EOF {
			return nil, fmt.Errorf("hashing staged piece %d: %w", pieceIndex, err)
		}
		fi, err := pf.Stat()
		if err != nil {
			return nil, fmt.Errorf("stat staged piece %d: %w", pieceIndex, err)
		}
		if n != fi.Size() {
			return nil, fmt.Errorf("staged piece %d size changed while hashing", pieceIndex)
		}
		hashes = h.Sum(hashes)
	}
	return hashes, nil
}

// close releases every open staging file handle. It is safe to call multiple times. On Windows in
// particular files must be closed before their directory can be removed.
func (s *stagedUpload) close() {
	for _, f := range s.pieceFiles {
		f.Close()
	}
	s.pieceFiles = nil
}

// commitUploadPieces copies every staged piece into the configured storage and marks it complete.
// The per-info-hash upload lock guarantees no other upload for the same info hash interleaves. If
// any write fails the error is returned so the caller can roll back.
func (h *Handler) commitUploadPieces(
	ctx context.Context,
	info *metainfo.Info,
	ih metainfo.Hash,
	staging *stagedUpload,
) (err error) {
	if h.Storage == nil {
		return errors.New("handler has no piece storage configured")
	}
	torrentStorage, err := h.Storage.OpenTorrent(ctx, info, ih)
	if err != nil {
		return fmt.Errorf("opening storage for torrent: %w", err)
	}
	defer torrentStorage.Close()

	for pieceIndex, pf := range staging.pieceFiles {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("upload cancelled while committing piece %d: %w", pieceIndex, err)
		}
		pieceLength := info.Piece(pieceIndex).Length()
		pieceStorage := torrentStorage.Piece(info.Piece(pieceIndex))

		// Idempotency for re-uploads of the same info hash. A piece already recorded as complete
		// already holds the bytes this info dictionary expects (the piece hash is part of the info),
		// so rewriting it would only fight read-only promoted files (file-based storage marks a
		// fully written file read-only, which cannot be renamed over on Windows). Leave complete
		// pieces untouched and write only the missing ones.
		if completion := pieceStorage.Completion(); completion.Ok && completion.Complete && completion.Err == nil {
			continue
		}

		n, err := pf.Seek(0, io.SeekStart)
		if err != nil || n != 0 {
			return fmt.Errorf("rewinding staged piece %d: %w", pieceIndex, err)
		}
		// Piece storage is addressed relative to the start of the piece, so each piece is written
		// at offset 0. Read the staged piece back in full first so a short read is caught here
		// rather than partially written into the real storage.
		pieceData, err := io.ReadAll(pf)
		if err != nil {
			return fmt.Errorf("reading staged piece %d for commit: %w", pieceIndex, err)
		}
		if int64(len(pieceData)) != pieceLength {
			return fmt.Errorf("staged piece %d has %d bytes, expected %d",
				pieceIndex, len(pieceData), pieceLength)
		}
		numWritten, err := pieceStorage.WriteAt(pieceData, 0)
		if err != nil {
			return fmt.Errorf("writing piece %d to storage: %w", pieceIndex, err)
		}
		if numWritten != len(pieceData) {
			return fmt.Errorf("writing piece %d: short write (%d of %d bytes)",
				pieceIndex, numWritten, len(pieceData))
		}
		// Release any cached write handles (and flush them) before marking the piece complete. File
		// based storage promotes a .part file by renaming it during MarkComplete, which on Windows
		// fails while another handle to the same path is open. Backends without CloseWriters treat
		// this as a no-op.
		if err := torrentStorage.CloseWriters(); err != nil {
			return fmt.Errorf("closing writers before completing piece %d: %w", pieceIndex, err)
		}
		if err := pieceStorage.MarkComplete(); err != nil {
			return fmt.Errorf("marking piece %d complete: %w", pieceIndex, err)
		}
	}
	return nil
}

// rollbackUploadPieces removes piece data written by a failed attempt so the next request for the
// same info hash starts clean. It best-effort marks every piece not complete, and if the handler
// has a whole-torrent delete hook (such as file-based storage), uses that instead. Rollback errors
// are logged but do not replace the original upload error.
func (h *Handler) rollbackUploadPieces(ih metainfo.Hash, info *metainfo.Info) {
	if h.DeleteTorrentData != nil {
		if err := h.DeleteTorrentData(ih); err != nil {
			h.Logger.Levelf(log.Error, "error deleting torrent data for %v during rollback: %v", ih, err)
		}
		return
	}
	if h.Storage == nil {
		return
	}
	torrentStorage, err := h.Storage.OpenTorrent(context.Background(), info, ih)
	if err != nil {
		h.Logger.Levelf(log.Error, "error reopening storage for rollback of %v: %v", ih, err)
		return
	}
	defer torrentStorage.Close()
	for pieceIndex := 0; pieceIndex < info.NumPieces(); pieceIndex++ {
		if err := torrentStorage.Piece(info.Piece(pieceIndex)).MarkNotComplete(); err != nil {
			h.Logger.Levelf(log.Error,
				"error marking piece %d not complete during rollback of %v: %v", pieceIndex, ih, err)
		}
	}
}

// publishUploadMetainfo makes a fully uploaded torrent visible: first the durable metainfo cache,
// then the running torrent client so /data, /info and /metainfo serve it immediately. This is only
// called after every piece has been committed, which is what keeps the metainfo ("the torrent is
// complete") consistent with the actual pieces.
func (h *Handler) publishUploadMetainfo(ih metainfo.Hash, mi *metainfo.MetaInfo) error {
	if err := h.saveMetaInfo(*mi, ih); err != nil {
		return fmt.Errorf("saving metainfo: %w", err)
	}
	// Merge the info into the live torrent if it is already known to the client (for instance a
	// download in progress or a previous cached access). A brand-new torrent picks the metainfo up
	// from the cache the first time it is requested, via withTorrentContext.
	if h.TC != nil {
		if t, ok := h.TC.Torrent(ih); ok {
			if err := t.SetInfoBytes(mi.InfoBytes); err != nil {
				return fmt.Errorf("applying info bytes to running torrent: %w", err)
			}
			if err := h.saveTorrentFile(t); err != nil {
				return fmt.Errorf("saving running torrent metainfo: %w", err)
			}
		}
	}
	return nil
}

// uploadErrorStatus maps upload failures onto HTTP status codes. Cancellation by the client is
// reported as a client-cancelled request rather than a 500.
func uploadErrorStatus(err error) int {
	if errors.Is(err, context.Canceled) {
		return httptoo.StatusClientCancelledRequest
	}
	return http.StatusInternalServerError
}
