package api

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ApolloF/syncer-server/protocol"
)

func TestBlobsCheck(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	have := e.putBlob(tok, "here")
	corrupt := e.putBlob(tok, "rotten")
	e.exec(`UPDATE blobs SET corrupt = 1 WHERE sha256 = ?`, corrupt)
	absent := hashOf([]byte("absent"))
	rec := e.do("POST", "/api/v1/blobs/check", tok, `{"hashes":["`+have+`","`+absent+`","`+corrupt+`","`+absent+`"]}`)
	expect(t, rec, http.StatusOK, "")
	var res protocol.BlobCheckResult
	decodeBody(t, rec, &res)
	if !slices.Equal(res.Missing, []string{absent, corrupt}) {
		t.Fatalf("missing %v", res.Missing)
	}
	many := make([]string, protocol.MaxCheckHashes+1)
	for i := range many {
		many[i] = `"` + have + `"`
	}
	for name, b := range map[string]string{
		"not json": "[",
		"bad hash": `{"hashes":["` + strings.ToUpper(have) + `"]}`,
		"too many": `{"hashes":[` + strings.Join(many, ",") + `]}`,
	} {
		t.Run(name, func(t *testing.T) {
			expect(t, e.do("POST", "/api/v1/blobs/check", tok, b), http.StatusBadRequest, protocol.CodeInvalid)
		})
	}
	big := `{"hashes":["` + strings.Repeat("a", maxSmallBody) + `"]}`
	expect(t, e.do("POST", "/api/v1/blobs/check", tok, big), http.StatusRequestEntityTooLarge, protocol.CodeTooLarge)
}

func TestPutAndGetBlob(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	content := "0123456789abcdef"
	h := e.putBlob(tok, content)
	rec := e.do("GET", "/api/v1/blobs/"+h, tok, "")
	expect(t, rec, http.StatusOK, "")
	if rec.Body.String() != content || rec.Header().Get("ETag") != `"`+h+`"` {
		t.Fatalf("GET: %q %v", rec.Body, rec.Header())
	}
	rec = e.send(req{method: "GET", path: "/api/v1/blobs/" + h, token: tok, header: map[string]string{"Range": "bytes=10-"}})
	expect(t, rec, http.StatusPartialContent, "")
	if rec.Body.String() != "abcdef" {
		t.Fatalf("Range: %q", rec.Body)
	}
	// Putting it again heals a corrupt mark.
	e.exec(`UPDATE blobs SET corrupt = 1 WHERE sha256 = ?`, h)
	expect(t, e.do("GET", "/api/v1/blobs/"+h, tok, ""), http.StatusNotFound, protocol.CodeNotFound)
	e.putBlob(tok, content)
	expect(t, e.do("GET", "/api/v1/blobs/"+h, tok, ""), http.StatusOK, "")

	expect(t, e.do("GET", "/api/v1/blobs/"+hashOf([]byte("nope")), tok, ""), http.StatusNotFound, protocol.CodeNotFound)
	expect(t, e.do("GET", "/api/v1/blobs/not-a-hash", tok, ""), http.StatusNotFound, protocol.CodeNotFound)
}

func TestPutBlobErrors(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	user := e.user("ann", 1000)
	tok, _ := e.pc(user, "Desk")
	put := func(hash, content string, length int64, hdr map[string]string) int {
		t.Helper()
		rec := e.send(req{method: "PUT", path: "/api/v1/blobs/" + hash, token: tok, body: strings.NewReader(content), length: length, header: hdr})
		return rec.Code
	}
	code := func(hash, content string, length int64, hdr map[string]string) string {
		t.Helper()
		rec := e.send(req{method: "PUT", path: "/api/v1/blobs/" + hash, token: tok, body: strings.NewReader(content), length: length, header: hdr})
		return errorCode(t, rec)
	}

	// A wrong hash leaves nothing visible.
	wrong := hashOf([]byte("something else"))
	if c := code(wrong, "content", 0, nil); c != protocol.CodeHashMismatch {
		t.Fatalf("wrong hash: %s", c)
	}
	if e.count(`SELECT count(*) FROM blobs`) != 0 {
		t.Fatal("a mismatched blob got a row")
	}
	if ok, _ := e.store.HasBlob(user, wrong); ok {
		t.Fatal("a mismatched blob is on disk")
	}

	if c := code("XYZ", "content", 0, nil); c != protocol.CodeInvalid {
		t.Errorf("bad hash: %s", c)
	}
	if c := code(hashOf([]byte("content")), "content", -1, nil); c != protocol.CodeInvalid {
		t.Errorf("no Content-Length: %s", c)
	}
	if c := code(hashOf([]byte("content")), "content", protocol.PartBytes+1, nil); c != protocol.CodeTooLarge {
		t.Errorf("over partBytes: %s", c)
	}

	// Quota 1000: 600 fit, 600 more do not, unless they protect saves.
	a, b := strings.Repeat("a", 600), strings.Repeat("b", 600)
	if s := put(hashOf([]byte(a)), a, 0, nil); s != http.StatusNoContent {
		t.Fatalf("first 600: %d", s)
	}
	if c := code(hashOf([]byte(b)), b, 0, nil); c != protocol.CodeQuotaExceeded {
		t.Fatalf("over quota: %s", c)
	}
	// A blob the library has costs nothing.
	if s := put(hashOf([]byte(a)), a, 0, nil); s != http.StatusNoContent {
		t.Fatalf("again: %d", s)
	}
	if s := put(hashOf([]byte(b)), b, 0, map[string]string{protocol.HeaderPurpose: protocol.PurposeProtect}); s != http.StatusNoContent {
		t.Fatalf("protect over quota: %d", s)
	}

	// Under the disk floor every upload is refused.
	e.free.Store(testMinFree - 1)
	c := strings.Repeat("c", 10)
	if got := code(hashOf([]byte(c)), c, 0, map[string]string{protocol.HeaderPurpose: protocol.PurposeProtect}); got != protocol.CodeServerFull {
		t.Fatalf("under the floor: %s", got)
	}
}

// Sending a blob again heals it when the scrub marked it corrupt or its file
// is gone. Its row counts against the quota already, so that costs nothing
// more and works in a library that has no room for it twice.
func TestPutBlobHealsInAFullLibrary(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	user := e.user("ann", 1000)
	tok, _ := e.pc(user, "Desk")
	content := strings.Repeat("s", 600)
	h := e.putBlob(tok, content)
	healed := func(what string) {
		t.Helper()
		rec := e.do("GET", "/api/v1/blobs/"+h, tok, "")
		if rec.Code != http.StatusOK || rec.Body.String() != content {
			t.Fatalf("%s: GET %d", what, rec.Code)
		}
		var lib protocol.Library
		decodeBody(t, e.do("GET", "/api/v1/library", tok, ""), &lib)
		if lib.Quota.Used != 600 {
			t.Fatalf("%s: used %d, want 600", what, lib.Quota.Used)
		}
	}

	e.exec(`UPDATE blobs SET corrupt = 1 WHERE sha256 = ?`, h)
	e.putBlob(tok, content)
	healed("corrupt")

	if err := e.store.RemoveBlob(user, h); err != nil {
		t.Fatal(err)
	}
	var res protocol.BlobCheckResult
	decodeBody(t, e.do("POST", "/api/v1/blobs/check", tok, `{"hashes":["`+h+`"]}`), &res)
	if !slices.Equal(res.Missing, []string{h}) {
		t.Fatalf("a blob without its file: missing %v", res.Missing)
	}
	e.putBlob(tok, content)
	healed("file gone")

	// New content still needs room.
	other := strings.Repeat("t", 600)
	expect(t, e.do("PUT", "/api/v1/blobs/"+hashOf([]byte(other)), tok, other), http.StatusInsufficientStorage, protocol.CodeQuotaExceeded)
}

func TestUploads(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	tok2, _ := e.pc(e.user("ann2", 10<<30), "Other")
	content := strings.Repeat("0123456789", 300)
	h := hashOf([]byte(content))

	rec := e.do("POST", "/api/v1/uploads", tok, `{"sha256":"`+h+`","size":3000}`)
	expect(t, rec, http.StatusCreated, "")
	var u protocol.Upload
	decodeBody(t, rec, &u)
	if u.ID == "" || u.Offset != 0 || u.Size != 3000 || rec.Header().Get(protocol.HeaderUploadOffset) != "0" {
		t.Fatalf("new upload %+v", u)
	}
	// The same PC and hash return the pending upload.
	rec = e.do("POST", "/api/v1/uploads", tok, `{"sha256":"`+h+`","size":3000}`)
	expect(t, rec, http.StatusOK, "")
	var again protocol.Upload
	decodeBody(t, rec, &again)
	if again.ID != u.ID {
		t.Fatalf("second POST made %s, want %s", again.ID, u.ID)
	}
	// Its full size counts against the quota.
	var lib protocol.Library
	decodeBody(t, e.do("GET", "/api/v1/library", tok, ""), &lib)
	if lib.Quota.Used != 3000 {
		t.Fatalf("used %d, want the reserved 3000", lib.Quota.Used)
	}

	patch := func(token string, offset int64, part string, length int64) *httptest.ResponseRecorder {
		return e.send(req{method: "PATCH", path: "/api/v1/uploads/" + u.ID, token: token, body: strings.NewReader(part), length: length,
			header: map[string]string{protocol.HeaderUploadOffset: strconv.FormatInt(offset, 10)}})
	}
	expect(t, patch(tok, 0, content[:1000], 0), http.StatusOK, "")
	expect(t, patch(tok, 0, content[:1000], 0), http.StatusConflict, protocol.CodeOffsetMismatch)
	expect(t, patch(tok, 1000, content[1000:2500], protocol.PartBytes+1), http.StatusRequestEntityTooLarge, protocol.CodeTooLarge)
	expect(t, patch(tok, 1000, content[1000:]+"extra", 0), http.StatusBadRequest, protocol.CodeInvalid)
	expect(t, patch(tok, 1000, content[1000:2000], -1), http.StatusBadRequest, protocol.CodeInvalid)
	rec = e.send(req{method: "PATCH", path: "/api/v1/uploads/" + u.ID, token: tok, body: strings.NewReader("x")})
	expect(t, rec, http.StatusBadRequest, protocol.CodeInvalid) // no Upload-Offset
	e.free.Store(testMinFree)
	expect(t, patch(tok, 1000, content[1000:2000], 0), http.StatusInsufficientStorage, protocol.CodeServerFull)
	e.free.Store(100 << 30)
	// Another library's PC cannot see or touch it.
	expect(t, e.send(req{method: "HEAD", path: "/api/v1/uploads/" + u.ID, token: tok2}), http.StatusNotFound, "")
	expect(t, patch(tok2, 1000, content[1000:2000], 0), http.StatusNotFound, protocol.CodeNotFound)
	expect(t, e.send(req{method: "HEAD", path: "/api/v1/uploads/nonsense", token: tok}), http.StatusNotFound, "")

	expect(t, patch(tok, 1000, content[1000:], 0), http.StatusOK, "")
	rec = e.do("GET", "/api/v1/blobs/"+h, tok, "")
	expect(t, rec, http.StatusOK, "")
	if rec.Body.String() != content {
		t.Fatal("the finished upload has other bytes")
	}
	if e.count(`SELECT count(*) FROM uploads`) != 0 {
		t.Fatal("the finished upload stays pending")
	}
	expect(t, e.send(req{method: "HEAD", path: "/api/v1/uploads/" + u.ID, token: tok}), http.StatusNotFound, "")

	for name, b := range map[string]string{
		"not json": "{",
		"bad hash": `{"sha256":"x","size":10}`,
		"size 0":   `{"sha256":"` + h + `","size":0}`,
	} {
		t.Run(name, func(t *testing.T) {
			expect(t, e.do("POST", "/api/v1/uploads", tok, b), http.StatusBadRequest, protocol.CodeInvalid)
		})
	}
	expect(t, e.do("POST", "/api/v1/uploads", tok, `{"sha256":"`+h+`","size":`+strconv.FormatInt(protocol.MaxFileBytes+1, 10)+`}`),
		http.StatusRequestEntityTooLarge, protocol.CodeTooLarge)
}

func TestUploadLastPartWithWrongHash(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	h := hashOf([]byte("the real content"))
	var u protocol.Upload
	decodeBody(t, e.do("POST", "/api/v1/uploads", tok, `{"sha256":"`+h+`","size":16}`), &u)
	rec := e.send(req{method: "PATCH", path: "/api/v1/uploads/" + u.ID, token: tok, body: strings.NewReader("not the content!"),
		header: map[string]string{protocol.HeaderUploadOffset: "0"}})
	expect(t, rec, http.StatusUnprocessableEntity, protocol.CodeHashMismatch)
	if e.count(`SELECT count(*) FROM blobs`)+e.count(`SELECT count(*) FROM uploads`) != 0 {
		t.Fatal("a mismatched upload left rows")
	}
}

// cutReader delivers n bytes and then fails, like a dropped connection.
type cutReader struct {
	r io.Reader
	n int
}

func (c *cutReader) Read(p []byte) (int, error) {
	if c.n <= 0 {
		return 0, errors.New("connection reset")
	}
	if len(p) > c.n {
		p = p[:c.n]
	}
	n, err := c.r.Read(p)
	c.n -= n
	return n, err
}

func TestUploadResumesFromHEADAfterACutAtAnyPart(t *testing.T) {
	t.Parallel()
	const part = 1000
	content := strings.Repeat("abcdefghij", 300) // three parts
	h := hashOf([]byte(content))
	for cut := range 3 {
		t.Run("part"+strconv.Itoa(cut), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
			var u protocol.Upload
			decodeBody(t, e.do("POST", "/api/v1/uploads", tok, `{"sha256":"`+h+`","size":3000}`), &u)
			send := func(offset int, body io.Reader) int {
				rec := e.send(req{method: "PATCH", path: "/api/v1/uploads/" + u.ID, token: tok, body: body, length: part,
					header: map[string]string{protocol.HeaderUploadOffset: strconv.Itoa(offset)}})
				return rec.Code
			}
			for k := range cut {
				if s := send(k*part, strings.NewReader(content[k*part:(k+1)*part])); s != http.StatusOK {
					t.Fatalf("part %d: %d", k, s)
				}
			}
			// Half the part arrives, then the connection drops.
			if s := send(cut*part, &cutReader{r: strings.NewReader(content[cut*part:]), n: part / 2}); s == http.StatusOK {
				t.Fatal("a cut part was accepted")
			}
			rec := e.send(req{method: "HEAD", path: "/api/v1/uploads/" + u.ID, token: tok})
			expect(t, rec, http.StatusOK, "")
			off, _ := strconv.Atoi(rec.Header().Get(protocol.HeaderUploadOffset))
			if off != cut*part || rec.Header().Get(protocol.HeaderUploadLength) != "3000" {
				t.Fatalf("HEAD after the cut: offset %d, length %s", off, rec.Header().Get(protocol.HeaderUploadLength))
			}
			for k := off / part; k < 3; k++ {
				if s := send(k*part, strings.NewReader(content[k*part:(k+1)*part])); s != http.StatusOK {
					t.Fatalf("resumed part %d: %d", k, s)
				}
			}
			got := e.do("GET", "/api/v1/blobs/"+h, tok, "")
			if got.Code != http.StatusOK || got.Body.String() != content {
				t.Fatalf("after resuming: %d, %d bytes", got.Code, got.Body.Len())
			}
		})
	}
}

func TestUploadExpiresAfter48Hours(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 10<<30), "Desk")
	h := hashOf([]byte("x"))
	var u protocol.Upload
	decodeBody(t, e.do("POST", "/api/v1/uploads", tok, `{"sha256":"`+h+`","size":1}`), &u)
	e.clock.Add(48 * time.Hour)
	expect(t, e.send(req{method: "HEAD", path: "/api/v1/uploads/" + u.ID, token: tok}), http.StatusNotFound, "")
	if e.count(`SELECT count(*) FROM uploads`) != 0 {
		t.Fatal("the expired upload is still reserved")
	}
	rec := e.do("POST", "/api/v1/uploads", tok, `{"sha256":"`+h+`","size":1}`)
	expect(t, rec, http.StatusCreated, "")
}

func TestUploadQuotaReserveAndFloor(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tok, _ := e.pc(e.user("ann", 1000), "Desk")
	h := hashOf([]byte("big"))
	post := func(size int64, protect bool) *httptest.ResponseRecorder {
		r := req{method: "POST", path: "/api/v1/uploads", token: tok, body: strings.NewReader(`{"sha256":"` + h + `","size":` + strconv.FormatInt(size, 10) + `}`)}
		if protect {
			r.header = map[string]string{protocol.HeaderPurpose: protocol.PurposeProtect}
		}
		return e.send(r)
	}
	expect(t, post(1001, false), http.StatusInsufficientStorage, protocol.CodeQuotaExceeded)
	// The protect reserve is 10 % of the quota, at least 256 MiB.
	expect(t, post(1000+256<<20+1, true), http.StatusInsufficientStorage, protocol.CodeQuotaExceeded)
	e.free.Store(testMinFree + 100)
	expect(t, post(200, true), http.StatusInsufficientStorage, protocol.CodeServerFull)
	e.free.Store(100 << 30)
	expect(t, post(1000+256<<20, true), http.StatusCreated, "")
}
