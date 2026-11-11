package main

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"
)

// hostilePropfind serves a PROPFIND answer built by body().
func hostilePropfind(t *testing.T, body func(w http.ResponseWriter)) *DavClient {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		body(w)
	}))
	t.Cleanup(srv.Close)
	return testClient(srv.URL, 0)
}

func allocatedMB() uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.TotalAlloc >> 20
}

// A server can send a PROPFIND answer that is cheap to send but expensive to
// parse: deeply nested elements made xml.Unmarshal allocate ~25x the body size.
func TestHostileDeeplyNestedPropfindIsRejectedCheaply(t *testing.T) {
	old := dav
	dav = hostilePropfind(t, func(w http.ResponseWriter) {
		fmt.Fprint(w, `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>/f</D:href><D:propstat><D:prop>`)
		chunk := strings.Repeat("<a>", 1<<16)
		for i := 0; i < 80; i++ { // ~15 MB of open tags, never closed
			fmt.Fprint(w, chunk)
		}
	})
	t.Cleanup(func() { dav = old })
	runtime.GC()
	before := allocatedMB()
	_, err := dav.Stat(context.Background(), "/f")
	used := allocatedMB() - before
	if err == nil {
		t.Fatal("a deeply nested, unterminated PROPFIND answer was accepted")
	}
	t.Logf("rejected with %v; allocated %d MB for a ~15 MB body", err, used)
	if used > 200 {
		t.Errorf("parsing a ~15 MB hostile body allocated %d MB, want under 200", used)
	}
}

// Many parses in flight at once must stay bounded too.
func TestPropfindParsesAreBoundedInParallel(t *testing.T) {
	old := dav
	dav = hostilePropfind(t, func(w http.ResponseWriter) {
		fmt.Fprint(w, `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:">`)
		for i := 0; i < 12000; i++ {
			fmt.Fprintf(w, `<D:response><D:href>/d/f%d</D:href><D:propstat><D:prop><D:resourcetype/><D:getcontentlength>1</D:getcontentlength></D:prop></D:propstat></D:response>`, i)
		}
		fmt.Fprint(w, `</D:multistatus>`)
	})
	dav.MaxConns = 32
	dav.davSem = make(davSem, 32)
	t.Cleanup(func() { dav = old })
	done := make(chan struct{})
	sampled := make(chan struct{})
	var peak uint64
	go func() {
		defer close(sampled)
		var m runtime.MemStats
		for {
			select {
			case <-done:
				return
			default:
				runtime.ReadMemStats(&m)
				if m.HeapInuse>>20 > peak {
					peak = m.HeapInuse >> 20
				}
				time.Sleep(2 * time.Millisecond)
			}
		}
	}()
	start := time.Now()
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		go func() { _, err := dav.Readdir(context.Background(), "/d", true); errs <- err }()
	}
	for i := 0; i < 12; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	close(done)
	<-sampled // the sampler owns peak until it has stopped
	t.Logf("12 parallel listings took %v", time.Since(start))
	t.Logf("peak heap in use with 12 parallel Readdir of a ~2.5 MB listing: %d MB", peak)
	if peak > 400 {
		t.Errorf("peak heap %d MB, want under 400: parses are not bounded", peak)
	}
}

// Deterministic check of the parse budget: with every slot taken, a PROPFIND
// parse must wait (and give up when its context ends), and proceed once a slot
// is free.
func TestPropfindParseWaitsForABudgetSlot(t *testing.T) {
	for i := 0; i < maxPropFindParses; i++ {
		propfindParses <- struct{}{}
	}
	body := `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>/f</D:href></D:response></D:multistatus>`
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	_, err := readMultiStatus(ctx, strings.NewReader(body))
	cancel()
	if err == nil {
		t.Fatal("parse ran although every budget slot was taken")
	}
	<-propfindParses // free one slot
	obj, err := readMultiStatus(context.Background(), strings.NewReader(body))
	for i := 1; i < maxPropFindParses; i++ {
		<-propfindParses
	}
	if err != nil || len(obj.Responses) != 1 {
		t.Fatalf("parse with a free slot: responses=%d err=%v", len(obj.Responses), err)
	}
	if len(propfindParses) != 0 {
		t.Fatalf("%d budget slots leaked", len(propfindParses))
	}
}

func TestCheckXMLDepth(t *testing.T) {
	ok := `<a><b><c/></b></a>`
	if err := checkXMLDepth([]byte(ok)); err != nil {
		t.Errorf("shallow document rejected: %v", err)
	}
	deep := strings.Repeat("<a>", maxPropFindDepth+1)
	if err := checkXMLDepth([]byte(deep)); err == nil {
		t.Error("document one level too deep was accepted")
	}
	exact := strings.Repeat("<a>", maxPropFindDepth) + strings.Repeat("</a>", maxPropFindDepth)
	if err := checkXMLDepth([]byte(exact)); err != nil {
		t.Errorf("document at the limit rejected: %v", err)
	}
	// markup tricks must not hide nesting: '>' and '/>' inside attribute values
	trick := strings.Repeat(`<a x="/>">`, maxPropFindDepth+1)
	if err := checkXMLDepth([]byte(trick)); err == nil {
		t.Error("nesting hidden behind '/>' inside attribute values was not counted")
	}
}

// Names a hostile or broken server sends in a directory listing: ".." would be
// followed out of the directory by getPath, control characters break tools and
// logs, overlong names are refused by the kernel anyway. They are dropped.
func TestReaddirDropsUnusableNames(t *testing.T) {
	old := dav
	dav = hostilePropfind(t, func(w http.ResponseWriter) {
		fmt.Fprint(w, `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:">`)
		entry := func(href string) {
			fmt.Fprintf(w, `<D:response><D:href>%s</D:href><D:propstat><D:prop><D:resourcetype/><D:getcontentlength>1</D:getcontentlength></D:prop></D:propstat></D:response>`, href)
		}
		fmt.Fprint(w, `<D:response><D:href>/d/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop></D:propstat></D:response>`)
		entry("/d/ok.txt")
		entry("/d/Film%20(2020).mkv")
		entry("/d/..")
		entry("/d/%2e%2e")
		entry("/d/nul%00byte")
		entry("/d/new%0Aline")
		entry("/d/tab%09name")
		entry("/d/" + strings.Repeat("x", 256))
		entry("/d/" + strings.Repeat("y", 255))
		fmt.Fprint(w, `</D:multistatus>`)
	})
	t.Cleanup(func() { dav = old })
	dd, err := dav.Readdir(context.Background(), "/d", true)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range dd {
		if d.Name != "." {
			got = append(got, d.Name)
		}
	}
	want := []string{"ok.txt", "Film (2020).mkv", strings.Repeat("y", 255)}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("entries = %q, want %q", got, want)
	}
}

// A realistic listing: the size of the directory that matters in practice
// (about 7000 entries, ~2.9 MB of XML as webdav-server-rs sends it).
func listing7000() []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`)
	for i := 0; i < 7000; i++ {
		fmt.Fprintf(&b, `<D:response><D:href>/movies/all/Some%%20Film%%20Number%%20%d%%20(20%02d)/</D:href><D:propstat><D:prop><D:creationdate>2025-04-22T04:02:43.639386Z</D:creationdate><D:getcontenttype>httpd/unix-directory</D:getcontenttype><D:getetag>22-65fdf3a82b175</D:getetag><D:getlastmodified>Mon, 09 Nov 2026 22:10:24 GMT</D:getlastmodified><D:lockdiscovery></D:lockdiscovery><D:resourcetype><D:collection></D:collection></D:resourcetype><D:supportedlock><D:lockentry><D:lockscope><D:exclusive></D:exclusive></D:lockscope><D:locktype><D:write></D:write></D:locktype></D:lockentry></D:supportedlock></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`, i, i%25)
	}
	b.WriteString(`</D:multistatus>`)
	return []byte(b.String())
}

func BenchmarkCheckXMLDepth7000(b *testing.B) {
	doc := listing7000()
	b.SetBytes(int64(len(doc)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := checkXMLDepth(doc); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPropfindUnmarshal7000(b *testing.B) {
	doc := listing7000()
	b.SetBytes(int64(len(doc)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		var obj MultiStatus
		if err := xml.Unmarshal(doc, &obj); err != nil || len(obj.Responses) != 7000 {
			b.Fatal(err, len(obj.Responses))
		}
	}
}

// Small answers skip the depth check; a nested one that small is cheap to
// parse anyway and the cheap path must stay cheap.
func TestSmallPropfindSkipsTheDepthCheck(t *testing.T) {
	deepButSmall := `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>/f</D:href><D:propstat><D:prop>` +
		strings.Repeat("<a>", maxPropFindDepth+5) + strings.Repeat("</a>", maxPropFindDepth+5) +
		`</D:prop></D:propstat></D:response></D:multistatus>`
	if len(deepButSmall) > depthCheckMinBody {
		t.Fatal("fixture is not small")
	}
	if _, err := readMultiStatus(context.Background(), strings.NewReader(deepButSmall)); err != nil {
		t.Fatalf("small nested answer rejected: %v", err)
	}
}

func BenchmarkReadMultiStatus7000(b *testing.B) {
	doc := listing7000()
	b.SetBytes(int64(len(doc)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		obj, err := readMultiStatus(context.Background(), strings.NewReader(string(doc)))
		if err != nil || len(obj.Responses) != 7000 {
			b.Fatal(err, len(obj.Responses))
		}
	}
}
