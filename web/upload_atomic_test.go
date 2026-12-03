package web

// End-to-end tests for the atomic one-time avatar upload flow.
//
// These tests exercise the real HTTP handlers against a real file-backed
// SQLite database (full schema/migrations applied) and a real avatar directory
// inside t.TempDir. No network or external services are used (the httptest
// server binds loopback only).
//
// Coverage map:
//   - TestAVFlowHappyPath                 (A1): success page + new URL serves image
//   - TestAVFlowConcurrentSameToken       (A2/A4): N concurrent POSTs, exactly one wins
//   - TestAVFlowFailureRecoveryDB         (A3/A4): commit failure releases token, retry succeeds
//   - TestAVFlowEncodeFailureRecovery     (A3): encode failure leaves no files, retry succeeds
//   - TestAVFlowValidationDoesNotConsume  (A6): oversize/non-image rejected, token reusable
//   - TestAVFlowPostSuccessLinkRejected   (A5): GET/POST after success refused, no form
//   - TestAVFlowVisibilityAtomicSwitch    (A7): readers see complete old or complete new avatar
//   - TestAVFlowDirectoryReconciliation    (A4): only account-referenced files remain

import (
	"bytes"
	"database/sql"
	"errors"
	"html/template"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/deemkeen/stegodon/db"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// avflowEnv bundles an isolated upload environment.
type avflowEnv struct {
	t          *testing.T
	rootDir    string
	avatarsDir string
	database   *db.DB
	engine     *gin.Engine
	accountID  uuid.UUID
	token      string

	oldFactory func() AvatarUploadStore
	oldDirFn   func() (string, error)
	oldEncoder func(io.Writer, image.Image) error
}

// newAVFlowEnv creates a temp root with a migrated SQLite database, one
// account and one valid upload token, and wires the upload/avatar routes onto
// a test gin engine with the package seams redirected at the temp directory.
func newAVFlowEnv(t *testing.T) *avflowEnv {
	t.Helper()

	gin.SetMode(gin.TestMode)

	rootDir := t.TempDir()
	avatarsDir := filepath.Join(rootDir, "avatars")
	if err := os.MkdirAll(avatarsDir, 0o700); err != nil {
		t.Fatalf("mkdir avatars: %v", err)
	}

	database, err := db.OpenFile(filepath.Join(rootDir, "test.db"))
	if err != nil {
		t.Fatalf("db.OpenFile: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	accountID := uuid.New()
	if err := database.InsertAccount(accountID, "avflow-user-"+uuid.NewString()[:8]); err != nil {
		t.Fatalf("InsertAccount: %v", err)
	}

	token := "avflow-token-" + uuid.NewString()
	if err := database.CreateUploadToken(accountID, token, "avatar", 10*time.Minute); err != nil {
		t.Fatalf("CreateUploadToken: %v", err)
	}

	engine := gin.New()
	engine.Use(gin.Recovery())
	tmpl := template.Must(template.ParseFS(embeddedTemplates, "templates/*.html"))
	engine.SetHTMLTemplate(tmpl)
	// The upload/avatar handlers take the app config for signature parity with
	// Router but do not use it on these paths.
	engine.GET("/upload/:token", func(c *gin.Context) { HandleUploadForm(c, nil) })
	engine.POST("/upload/:token", func(c *gin.Context) { HandleUploadSubmit(c, nil) })
	engine.GET("/avatars/:filename", func(c *gin.Context) { ServeAvatar(c, nil) })

	env := &avflowEnv{
		t:          t,
		rootDir:    rootDir,
		avatarsDir: avatarsDir,
		database:   database,
		engine:     engine,
		accountID:  accountID,
		token:      token,
	}

	env.oldFactory = avatarStoreFactory
	avatarStoreFactory = func() AvatarUploadStore { return database }
	t.Cleanup(func() { avatarStoreFactory = env.oldFactory })

	env.oldDirFn = avatarDirResolver
	avatarDirResolver = func() (string, error) { return avatarsDir, nil }
	t.Cleanup(func() { avatarDirResolver = env.oldDirFn })

	env.oldEncoder = encodeAvatarPNG
	t.Cleanup(func() { encodeAvatarPNG = env.oldEncoder })

	return env
}

// avflowResult is a recorded HTTP response. Body is the raw recorder body;
// for binary image responses the byte round-trip through string is exact in Go.
type avflowResult struct {
	Code int
	Body string
}

// avflowDo performs a request through the test engine and returns the result.
func (e *avflowEnv) do(req *http.Request) avflowResult {
	e.t.Helper()
	rec := httptest.NewRecorder()
	e.engine.ServeHTTP(rec, req)
	return avflowResult{Code: rec.Code, Body: rec.Body.String()}
}

// avflowMultipartBody builds a multipart request body with one file field.
func avflowMultipartBody(t *testing.T, fieldName, filename string, content []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile(fieldName, filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatalf("write part: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	return buf.Bytes(), mw.FormDataContentType()
}

// avflowPostUploadRequest builds a POST /upload/:token request.
func (e *avflowEnv) postUploadRequest(filename string, content []byte) *http.Request {
	e.t.Helper()
	return e.postUploadRequestForToken(e.token, filename, content)
}

// postUploadRequestForToken builds a POST for an arbitrary token of this env's
// account (used when a test needs two sequential uploads).
func (e *avflowEnv) postUploadRequestForToken(token, filename string, content []byte) *http.Request {
	e.t.Helper()
	body, contentType := avflowMultipartBody(e.t, "avatar", filename, content)
	req := httptest.NewRequest(http.MethodPost, "/upload/"+token, bytes.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	return req
}

// newToken creates an additional valid upload token for the env account.
func (e *avflowEnv) newToken() string {
	e.t.Helper()
	token := "avflow-token-" + uuid.NewString()
	if err := e.database.CreateUploadToken(e.accountID, token, "avatar", 10*time.Minute); err != nil {
		e.t.Fatalf("CreateUploadToken extra: %v", err)
	}
	return token
}

func avflowGetRequest(path string) *http.Request {
	return httptest.NewRequest(http.MethodGet, path, nil)
}

// avflowPNGBytes encodes a deterministic PNG. If noisy is true the pixels are
// pseudo-random so the encoded output is non-trivial.
func avflowPNGBytes(t *testing.T, w, h int, base color.RGBA, noisy bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if noisy {
				v := uint8((x*31 + y*17 + x*y*7) & 0xff)
				img.Set(x, y, color.RGBA{R: v, G: uint8(v*2 + 1), B: uint8(v*3 + 2), A: 255})
			} else {
				img.Set(x, y, base)
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png encode: %v", err)
	}
	return buf.Bytes()
}

func avflowDecodePNG(t *testing.T, data []byte) image.Image {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode served PNG: %v", err)
	}
	return img
}

func (e *avflowEnv) dirFiles() []string {
	e.t.Helper()
	entries, err := os.ReadDir(e.avatarsDir)
	if err != nil {
		e.t.Fatalf("ReadDir avatars: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	return names
}

var avflowAvatarURLRe = regexp.MustCompile(`^/avatars/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\.png$`)

func (e *avflowEnv) currentAvatarURL() string {
	e.t.Helper()
	errAcc, acc := e.database.ReadAccById(e.accountID)
	if errAcc != nil || acc == nil {
		e.t.Fatalf("ReadAccById: %v", errAcc)
	}
	return acc.AvatarURL
}

func (e *avflowEnv) servedAvatar(name string) avflowResult {
	e.t.Helper()
	return e.do(avflowGetRequest("/avatars/" + name))
}

// avflowAssertSolidColor decodes served bytes and checks every pixel.
func avflowAssertSolidColor(t *testing.T, data []byte, want color.RGBA) {
	t.Helper()
	img := avflowDecodePNG(t, data)
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, a := img.At(x, y).RGBA()
			got := color.RGBA{
				R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(bl >> 8), A: uint8(a >> 8),
			}
			if got != want {
				t.Fatalf("pixel at (%d,%d) = %+v, want %+v (image %dx%d)", x, y, got, want, b.Dx(), b.Dy())
			}
		}
	}
}

func avflowMustWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// avflowRejectionMessage reports whether a 400 upload page carries the required
// "link invalid/expired or being processed" guidance (either branch).
func avflowRejectionMessage(body string) bool {
	low := strings.ToLower(body)
	return strings.Contains(low, "invalid or expired") ||
		strings.Contains(low, "processing") ||
		strings.Contains(low, "being processed") ||
		strings.Contains(low, "already been used")
}

// ---------------------------------------------------------------------------
// A1: happy path
// ---------------------------------------------------------------------------

func TestAVFlowHappyPath(t *testing.T) {
	env := newAVFlowEnv(t)

	pngData := avflowPNGBytes(t, 120, 80, color.RGBA{R: 10, G: 200, B: 90, A: 255}, false)
	resp := env.do(env.postUploadRequest("avatar.png", pngData))

	if resp.Code != http.StatusOK {
		t.Fatalf("expected 200 success page, got %d body=%s", resp.Code, resp.Body)
	}
	if !strings.Contains(resp.Body, "Avatar uploaded successfully") {
		t.Fatalf("success page missing success message: %s", resp.Body)
	}

	avatarURL := env.currentAvatarURL()
	if !avflowAvatarURLRe.MatchString(avatarURL) {
		t.Fatalf("account avatar URL %q does not match /avatars/<uuid>.png", avatarURL)
	}
	filename := strings.TrimPrefix(avatarURL, "/avatars/")

	imgResp := env.servedAvatar(filename)
	if imgResp.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", avatarURL, imgResp.Code)
	}
	avflowAssertSolidColor(t, []byte(imgResp.Body), color.RGBA{R: 10, G: 200, B: 90, A: 255})

	files := env.dirFiles()
	if len(files) != 1 || files[0] != filename {
		t.Fatalf("avatar dir files = %v, want only %s", files, filename)
	}

	if _, err := env.database.ReadUploadToken(env.token); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("token should be deleted after success, err=%v", err)
	}
}

// ---------------------------------------------------------------------------
// A5: the original link is refused after success and shows no form
// ---------------------------------------------------------------------------

func TestAVFlowPostSuccessLinkRejected(t *testing.T) {
	env := newAVFlowEnv(t)

	pngData := avflowPNGBytes(t, 64, 64, color.RGBA{R: 1, G: 2, B: 3, A: 255}, false)
	if resp := env.do(env.postUploadRequest("a.png", pngData)); resp.Code != http.StatusOK {
		t.Fatalf("initial upload failed: %d %s", resp.Code, resp.Body)
	}

	formResp := env.do(avflowGetRequest("/upload/" + env.token))
	if formResp.Code != http.StatusBadRequest {
		t.Fatalf("GET consumed link status = %d, want 400", formResp.Code)
	}
	if !strings.Contains(formResp.Body, "Invalid or expired upload link") {
		t.Fatalf("GET consumed link should show invalid message: %s", formResp.Body)
	}
	if strings.Contains(formResp.Body, `<form class="upload-form"`) || strings.Contains(formResp.Body, `name="avatar"`) {
		t.Fatal("consumed link must not render the submit form")
	}

	postResp := env.do(env.postUploadRequest("a.png", pngData))
	if postResp.Code != http.StatusBadRequest {
		t.Fatalf("POST consumed link status = %d, want 400", postResp.Code)
	}
	if !avflowRejectionMessage(postResp.Body) {
		t.Fatalf("POST consumed link should be rejected with invalid/processing message: %s", postResp.Body)
	}

	avatarURL := env.currentAvatarURL()
	imgResp := env.servedAvatar(filepath.Base(avatarURL))
	if imgResp.Code != http.StatusOK {
		t.Fatalf("new avatar should remain available: %d", imgResp.Code)
	}
}

// ---------------------------------------------------------------------------
// A6: size/type validation still works and never consumes the token
// ---------------------------------------------------------------------------

func TestAVFlowValidationDoesNotConsumeToken(t *testing.T) {
	env := newAVFlowEnv(t)

	badType := []byte("this is plain text, definitely not a PNG or JPEG")
	resp := env.do(env.postUploadRequest("fake.png", badType))
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("non-image upload status = %d, want 400", resp.Code)
	}
	if !strings.Contains(resp.Body, "Invalid file type") {
		t.Fatalf("expected invalid type message, got: %s", resp.Body)
	}

	oversized := make([]byte, 2*1024*1024+256*1024)
	for i := range oversized {
		oversized[i] = byte(i % 251)
	}
	resp = env.do(env.postUploadRequest("big.png", oversized))
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("oversized upload status = %d, want 400", resp.Code)
	}
	if !strings.Contains(resp.Body, "File too large") &&
		!strings.Contains(resp.Body, "Please select a file") {
		t.Fatalf("expected size/parse error message, got: %s", resp.Body)
	}

	if files := env.dirFiles(); len(files) != 0 {
		t.Fatalf("rejected uploads left files: %v", files)
	}

	good := avflowPNGBytes(t, 96, 96, color.RGBA{R: 50, G: 60, B: 70, A: 255}, false)
	success := env.do(env.postUploadRequest("good.png", good))
	if success.Code != http.StatusOK || !strings.Contains(success.Body, "Avatar uploaded successfully") {
		t.Fatalf("retry with valid image after validation failures failed: code=%d body=%s", success.Code, success.Body)
	}

	avatarURL := env.currentAvatarURL()
	if !avflowAvatarURLRe.MatchString(avatarURL) {
		t.Fatalf("unexpected avatar URL %q", avatarURL)
	}
	if files := env.dirFiles(); len(files) != 1 || files[0] != filepath.Base(avatarURL) {
		t.Fatalf("dir files after recovery = %v, want %s", files, filepath.Base(avatarURL))
	}
}

// ---------------------------------------------------------------------------
// A3 + A4: database commit failure releases the token and cleans files
// ---------------------------------------------------------------------------

// avflowCommitHookStore wraps the real store and injects a failure in
// CompleteAvatarUpload, optionally blocking there until released.
type avflowCommitHookStore struct {
	AvatarUploadStore
	mu          sync.Mutex
	failCommit  bool
	commitCalls int
	entered     chan string // receives the avatarURL when commit is reached
	release     chan struct{}
	blockCommit bool
}

func (s *avflowCommitHookStore) CompleteAvatarUpload(claim *db.UploadTokenClaim, accountID uuid.UUID, avatarURL string) error {
	s.mu.Lock()
	s.commitCalls++
	fail := s.failCommit
	block := s.blockCommit
	entered := s.entered
	release := s.release
	s.mu.Unlock()

	if block && entered != nil {
		select {
		case entered <- avatarURL:
		default:
		}
		<-release
	}
	if fail {
		return errors.New("injected account update failure")
	}
	return s.AvatarUploadStore.CompleteAvatarUpload(claim, accountID, avatarURL)
}

func (s *avflowCommitHookStore) commitCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commitCalls
}

func TestAVFlowFailureRecoveryDB(t *testing.T) {
	env := newAVFlowEnv(t)

	hook := &avflowCommitHookStore{
		AvatarUploadStore: env.database,
		failCommit:        true,
	}
	avatarStoreFactory = func() AvatarUploadStore { return hook }
	t.Cleanup(func() { avatarStoreFactory = env.oldFactory })

	pngData := avflowPNGBytes(t, 100, 100, color.RGBA{R: 200, G: 30, B: 30, A: 255}, false)

	failed := env.do(env.postUploadRequest("avatar.png", pngData))
	if failed.Code != http.StatusInternalServerError {
		t.Fatalf("failed commit status = %d, want 500, body=%s", failed.Code, failed.Body)
	}
	if !strings.Contains(failed.Body, "Server error") {
		t.Fatalf("expected server error page, got: %s", failed.Body)
	}
	if hook.commitCount() != 1 {
		t.Fatalf("expected exactly one commit attempt, got %d", hook.commitCount())
	}

	info, err := env.database.ReadUploadToken(env.token)
	if err != nil {
		t.Fatalf("token missing after failed commit: %v", err)
	}
	if info.Status != db.UploadTokenStatusActive {
		t.Fatalf("token status after failure = %q, want active", info.Status)
	}
	if _, _, err := env.database.ValidateUploadToken(env.token); err != nil {
		t.Fatalf("ValidateUploadToken after failure: %v", err)
	}

	if files := env.dirFiles(); len(files) != 0 {
		t.Fatalf("failed commit left files in avatar dir: %v", files)
	}
	if env.currentAvatarURL() != "" {
		t.Fatalf("account avatar must not change on failed commit, got %q", env.currentAvatarURL())
	}

	hook.mu.Lock()
	hook.failCommit = false
	hook.mu.Unlock()

	success := env.do(env.postUploadRequest("avatar.png", pngData))
	if success.Code != http.StatusOK || !strings.Contains(success.Body, "Avatar uploaded successfully") {
		t.Fatalf("retry after failure did not succeed: code=%d body=%s", success.Code, success.Body)
	}

	avatarURL := env.currentAvatarURL()
	if !avflowAvatarURLRe.MatchString(avatarURL) {
		t.Fatalf("avatar URL after retry %q invalid", avatarURL)
	}
	if files := env.dirFiles(); len(files) != 1 || files[0] != filepath.Base(avatarURL) {
		t.Fatalf("dir files after recovery = %v, want only %s", files, filepath.Base(avatarURL))
	}
	served := env.servedAvatar(filepath.Base(avatarURL))
	if served.Code != http.StatusOK {
		t.Fatalf("new avatar not served: %d", served.Code)
	}
}

// ---------------------------------------------------------------------------
// A3: encoding failure recovers and cleans the staging file
// ---------------------------------------------------------------------------

func TestAVFlowEncodeFailureRecovery(t *testing.T) {
	env := newAVFlowEnv(t)

	encodeAvatarPNG = func(w io.Writer, img image.Image) error {
		return errors.New("injected png encode failure")
	}

	pngData := avflowPNGBytes(t, 80, 80, color.RGBA{R: 1, G: 1, B: 1, A: 255}, false)
	failed := env.do(env.postUploadRequest("avatar.png", pngData))
	if failed.Code != http.StatusInternalServerError {
		t.Fatalf("encode failure status = %d, want 500", failed.Code)
	}

	if files := env.dirFiles(); len(files) != 0 {
		t.Fatalf("encode failure left staging files: %v", files)
	}
	info, err := env.database.ReadUploadToken(env.token)
	if err != nil {
		t.Fatalf("token should still exist after encode failure: %v", err)
	}
	if info.Status != db.UploadTokenStatusActive {
		t.Fatalf("token status = %q, want active", info.Status)
	}

	encodeAvatarPNG = env.oldEncoder

	success := env.do(env.postUploadRequest("avatar.png", pngData))
	if success.Code != http.StatusOK {
		t.Fatalf("retry after encode failure failed: %d %s", success.Code, success.Body)
	}
	if files := env.dirFiles(); len(files) != 1 {
		t.Fatalf("expected exactly one referenced avatar after retry, got %v", files)
	}
}

// ---------------------------------------------------------------------------
// A2 + A4: many simultaneous submissions, exactly one succeeds
// ---------------------------------------------------------------------------

func TestAVFlowConcurrentSameTokenOnlyOneSucceeds(t *testing.T) {
	env := newAVFlowEnv(t)

	const n = 16
	noisyPNG := avflowPNGBytes(t, 256, 256, color.RGBA{}, true)
	// Build the multipart body once; every request gets its own reader.
	body, contentType := avflowMultipartBody(t, "avatar", "concurrent.png", noisyPNG)

	srv := httptest.NewServer(env.engine)
	defer srv.Close()

	start := make(chan struct{})
	ready := make(chan struct{}, n)
	var wg sync.WaitGroup
	results := make(chan avflowResult, n)

	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/upload/"+env.token, bytes.NewReader(body))
			if err != nil {
				t.Errorf("new request: %v", err)
				return
			}
			req.Header.Set("Content-Type", contentType)

			ready <- struct{}{}
			<-start

			client := &http.Client{Timeout: 30 * time.Second}
			resp, err := client.Do(req)
			if err != nil {
				t.Errorf("concurrent POST: %v", err)
				return
			}
			defer resp.Body.Close()
			bodyBytes, _ := io.ReadAll(resp.Body)
			results <- avflowResult{Code: resp.StatusCode, Body: string(bodyBytes)}
		}()
	}

	for range n {
		<-ready
	}
	close(start)
	wg.Wait()
	close(results)

	var successes, rejected int
	for res := range results {
		switch {
		case res.Code == http.StatusOK && strings.Contains(res.Body, "Avatar uploaded successfully"):
			successes++
		case res.Code == http.StatusBadRequest:
			rejected++
			if !avflowRejectionMessage(res.Body) {
				t.Errorf("rejected response lacks invalid/processing message: %s", res.Body)
			}
		default:
			t.Errorf("unexpected response status %d: %s", res.Code, res.Body)
		}
	}

	if successes != 1 {
		t.Fatalf("expected exactly 1 successful concurrent submission, got %d (rejected=%d)", successes, rejected)
	}
	if rejected != n-1 {
		t.Fatalf("expected %d rejections, got %d", n-1, rejected)
	}

	if _, err := env.database.ReadUploadToken(env.token); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("token should be deleted after the winning upload, err=%v", err)
	}

	avatarURL := env.currentAvatarURL()
	if !avflowAvatarURLRe.MatchString(avatarURL) {
		t.Fatalf("avatar URL %q invalid", avatarURL)
	}
	filename := filepath.Base(avatarURL)
	files := env.dirFiles()
	if len(files) != 1 || files[0] != filename {
		t.Fatalf("avatar dir %v, want exactly [%s] (no orphan/duplicate files)", files, filename)
	}

	imgResp := env.servedAvatar(filename)
	if imgResp.Code != http.StatusOK {
		t.Fatalf("winning avatar not served: %d", imgResp.Code)
	}
	img := avflowDecodePNG(t, []byte(imgResp.Body))
	if img.Bounds().Dx() != 256 || img.Bounds().Dy() != 256 {
		t.Fatalf("winner avatar dimensions = %v, want 256x256", img.Bounds())
	}
}

// ---------------------------------------------------------------------------
// A7: visibility of the file/URL switch under a blocked commit, with
// concurrent reads and a competing submission
// ---------------------------------------------------------------------------

func TestAVFlowVisibilityAtomicSwitch(t *testing.T) {
	env := newAVFlowEnv(t)

	red := color.RGBA{R: 255, G: 0, B: 0, A: 255}
	firstPNG := avflowPNGBytes(t, 100, 100, red, false)
	first := env.do(env.postUploadRequest("red.png", firstPNG))
	if first.Code != http.StatusOK {
		t.Fatalf("first upload failed: %d %s", first.Code, first.Body)
	}
	urlA := env.currentAvatarURL()
	nameA := filepath.Base(urlA)

	// The red upload consumed env.token; the blocked blue upload uses a fresh
	// second token for the same account.
	token2 := env.newToken()

	hook := &avflowCommitHookStore{
		AvatarUploadStore: env.database,
		blockCommit:       true,
		entered:           make(chan string, 1),
		release:           make(chan struct{}),
	}
	avatarStoreFactory = func() AvatarUploadStore { return hook }
	t.Cleanup(func() { avatarStoreFactory = env.oldFactory })

	blue := color.RGBA{R: 0, G: 0, B: 255, A: 255}
	secondPNG := avflowPNGBytes(t, 120, 90, blue, false)
	secondReq := env.postUploadRequestForToken(token2, "blue.png", secondPNG)

	postDone := make(chan avflowResult, 1)
	go func() {
		rec := httptest.NewRecorder()
		env.engine.ServeHTTP(rec, secondReq)
		postDone <- avflowResult{Code: rec.Code, Body: rec.Body.String()}
	}()

	var urlB string
	select {
	case urlB = <-hook.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for commit hook")
	}
	nameB := filepath.Base(urlB)
	if !avflowAvatarURLRe.MatchString(urlB) {
		t.Fatalf("hook captured invalid avatar URL %q", urlB)
	}

	if got := env.currentAvatarURL(); got != urlA {
		t.Fatalf("account URL changed before commit: got %q want %q", got, urlA)
	}

	oldResp := env.servedAvatar(nameA)
	if oldResp.Code != http.StatusOK {
		t.Fatalf("old avatar read during switch = %d", oldResp.Code)
	}
	avflowAssertSolidColor(t, []byte(oldResp.Body), red)

	newResp := env.servedAvatar(nameB)
	if newResp.Code != http.StatusOK {
		t.Fatalf("new avatar read during switch = %d (file should be complete)", newResp.Code)
	}
	avflowAssertSolidColor(t, []byte(newResp.Body), blue)

	competitor := env.do(env.postUploadRequestForToken(token2, "competitor.png", secondPNG))
	if competitor.Code != http.StatusBadRequest {
		t.Fatalf("concurrent competitor status = %d, want 400", competitor.Code)
	}
	if !avflowRejectionMessage(competitor.Body) {
		t.Fatalf("competitor should get invalid/processing message: %s", competitor.Body)
	}
	filesDuringCommit := env.dirFiles()
	if len(filesDuringCommit) != 2 {
		t.Fatalf("during commit dir = %v, want exactly old and new files", filesDuringCommit)
	}

	close(hook.release)
	select {
	case res := <-postDone:
		if res.Code != http.StatusOK || !strings.Contains(res.Body, "Avatar uploaded successfully") {
			t.Fatalf("blocked upload finished with code=%d body=%s", res.Code, res.Body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("blocked upload did not finish after release")
	}

	if got := env.currentAvatarURL(); got != urlB {
		t.Fatalf("account URL after commit = %q want %q", got, urlB)
	}
	afterNew := env.servedAvatar(nameB)
	if afterNew.Code != http.StatusOK {
		t.Fatalf("new avatar after commit = %d", afterNew.Code)
	}
	avflowAssertSolidColor(t, []byte(afterNew.Body), blue)

	afterOld := env.servedAvatar(nameA)
	if afterOld.Code != http.StatusNotFound {
		t.Fatalf("superseded old avatar should be removed (404), got %d", afterOld.Code)
	}

	filesAfter := env.dirFiles()
	if len(filesAfter) != 1 || filesAfter[0] != nameB {
		t.Fatalf("dir after switch = %v, want only %s", filesAfter, nameB)
	}

	if _, err := env.database.ReadUploadToken(token2); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("second token should be consumed after switch, err=%v", err)
	}
}

// ---------------------------------------------------------------------------
// A4: reconciliation removes orphans and staging artifacts, keeps referenced
// ---------------------------------------------------------------------------

func TestAVFlowDirectoryReconciliation(t *testing.T) {
	env := newAVFlowEnv(t)

	imgA := avflowPNGBytes(t, 50, 50, color.RGBA{R: 1, G: 2, B: 3, A: 255}, false)
	if r := env.do(env.postUploadRequest("a.png", imgA)); r.Code != http.StatusOK {
		t.Fatalf("upload A failed: %d", r.Code)
	}
	nameA := filepath.Base(env.currentAvatarURL())

	orphanName := uuid.NewString() + ".png"
	avflowMustWrite(t, filepath.Join(env.avatarsDir, orphanName), []byte("orphan"))
	stagingName := ".avatar-staging-deadbeef.tmp"
	avflowMustWrite(t, filepath.Join(env.avatarsDir, stagingName), []byte("half"))
	legacyName := env.accountID.String() + ".png"
	avflowMustWrite(t, filepath.Join(env.avatarsDir, legacyName), []byte("legacy"))

	if files := env.dirFiles(); len(files) != 4 {
		t.Fatalf("pre-sweep files = %v, want 4", files)
	}

	// Second successful upload (new token) triggers the post-commit sweep.
	token2 := env.newToken()
	imgB := avflowPNGBytes(t, 50, 50, color.RGBA{R: 9, G: 8, B: 7, A: 255}, false)
	if r := env.do(env.postUploadRequestForToken(token2, "b.png", imgB)); r.Code != http.StatusOK {
		t.Fatalf("upload B failed: %d %s", r.Code, r.Body)
	}
	nameB := filepath.Base(env.currentAvatarURL())

	files := env.dirFiles()
	if len(files) != 1 || files[0] != nameB {
		t.Fatalf("after reconciliation dir = %v, want only referenced %s", files, nameB)
	}
	for _, gone := range []string{nameA, orphanName, stagingName, legacyName} {
		if _, err := os.Stat(filepath.Join(env.avatarsDir, gone)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed (stat err=%v)", gone, err)
		}
	}

	dir2 := t.TempDir()
	unreferenced := "unreferenced-file.png"
	avflowMustWrite(t, filepath.Join(dir2, unreferenced), []byte("keep"))
	avflowMustWrite(t, filepath.Join(dir2, "ref.png"), []byte("ref"))
	avflowMustWrite(t, filepath.Join(dir2, ".avatar-staging-x.tmp"), []byte("tmp"))
	referenced := map[string]struct{}{"ref.png": {}}
	removed, err := reconcileAvatarDirectory(dir2, referenced)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if removed != 2 {
		t.Fatalf("reconcile removed %d files, want 2", removed)
	}
	if _, err := os.Stat(filepath.Join(dir2, "ref.png")); err != nil {
		t.Fatalf("referenced file must survive: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Pure helper coverage for URL basename handling
// ---------------------------------------------------------------------------

func TestAVFlowStartupCleanup(t *testing.T) {
	env := newAVFlowEnv(t)

	img := avflowPNGBytes(t, 40, 40, color.RGBA{R: 7, G: 7, B: 7, A: 255}, false)
	if r := env.do(env.postUploadRequest("a.png", img)); r.Code != http.StatusOK {
		t.Fatalf("upload failed: %d %s", r.Code, r.Body)
	}
	referencedName := filepath.Base(env.currentAvatarURL())

	// Plant leftovers as a crashed/old version would leave them.
	avflowMustWrite(t, filepath.Join(env.avatarsDir, uuid.NewString()+".png"), []byte("orphan"))
	avflowMustWrite(t, filepath.Join(env.avatarsDir, ".avatar-staging-crash.tmp"), []byte("partial"))

	CleanupOrphanedAvatars()

	files := env.dirFiles()
	if len(files) != 1 || files[0] != referencedName {
		t.Fatalf("startup cleanup left files %v, want only %s", files, referencedName)
	}
}

// ---------------------------------------------------------------------------
// Pure helper coverage for URL basename handling
// ---------------------------------------------------------------------------

func TestAVFlowAvatarURLBasename(t *testing.T) {
	cases := []struct {
		url  string
		want string
	}{
		{"/avatars/123e4567-e89b-12d3-a456-426614174000.png", "123e4567-e89b-12d3-a456-426614174000.png"},
		{"/avatars/abc.PNG", "abc.PNG"},
		{"https://example.com/avatars/x.png", ""},
		{"", ""},
		{"/avatars/", ""},
	}
	for _, tc := range cases {
		if got := avatarURLBasename(tc.url); got != tc.want {
			t.Errorf("avatarURLBasename(%q) = %q, want %q", tc.url, got, tc.want)
		}
	}
}
