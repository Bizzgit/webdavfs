package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"bazil.org/fuse"
)

// PropFind used to strip the quotes from the ETag and strongETag then refused
// the unquoted value, so every Dnode had an empty ETag: no If-Match was ever
// sent and the replaced-file guard in the read path was inert. Some servers
// (webdav-server-rs) send the property without quotes but the ETag header with
// them, so the fix quotes a bare value instead of stripping it.
func TestQuoteETag(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`35da9-153f-65db190c32142`, `"35da9-153f-65db190c32142"`}, // bare, as webdav-server-rs sends it
		{`"abc"`, `"abc"`},                                         // already quoted
		{`  "abc"  `, `"abc"`},
		{`W/"abc"`, `W/"abc"`}, // weak: left alone, strongETag refuses it
		{``, ``},
		{`a"b`, `a"b`}, // not a plain token
		{"a\nb", "a\nb"},
	} {
		if got := quoteETag(c.in); got != c.want {
			t.Errorf("quoteETag(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	for _, c := range []struct{ in, want string }{
		{`35da9-153f`, `"35da9-153f"`},
		{`"abc"`, `"abc"`},
		{`W/"abc"`, ``},
		{`a"b`, ``},
	} {
		if got := strongETag(quoteETag(c.in)); got != c.want {
			t.Errorf("strongETag(quoteETag(%q)) = %q, want %q", c.in, got, c.want)
		}
	}
}

// etagServer answers every PROPFIND with the given getetag text.
func etagServer(t *testing.T, etag string) *DavClient {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:"><D:response><D:href>%s</D:href><D:propstat><D:prop>
<D:resourcetype/><D:getcontentlength>1234</D:getcontentlength>
<D:getlastmodified>Mon, 02 Jan 2006 15:04:05 GMT</D:getlastmodified>
<D:getetag>%s</D:getetag></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`, r.URL.Path, etag)
	}))
	t.Cleanup(srv.Close)
	return testClient(srv.URL, 0)
}

func TestStatAndNodeKeepAUsableETag(t *testing.T) {
	for _, c := range []struct{ prop, want string }{
		{`35da9-153f-65db190c32142`, `"35da9-153f-65db190c32142"`}, // bare
		{`&quot;abc&quot;`, `"abc"`},                              // quoted
		{`W/&quot;abc&quot;`, ``},                                  // weak: no If-Match
	} {
		oldDav, oldFS := dav, FS
		dav = etagServer(t, c.prop)
		FS = &WebdavFS{blockSize: 4096}
		dn, err := dav.Stat(context.Background(), "/f")
		if err != nil {
			t.Fatal(err)
		}
		if got := strongETag(dn.ETag); got != c.want {
			t.Errorf("getetag %q: usable ETag = %q, want %q (Dnode.ETag=%q)", c.prop, got, c.want, dn.ETag)
		}
		// and through the node layer
		root := &Node{Dnode: Dnode{IsDir: true}, Inode: 1, Child: map[string]*Node{}}
		n, err := root.Lookup(context.Background(), &fuse.LookupRequest{Name: "f"}, &fuse.LookupResponse{})
		if err != nil {
			t.Fatal(err)
		}
		if got := n.(*Node).ETag; strongETag(got) != c.want {
			t.Errorf("getetag %q: node ETag = %q, want usable %q", c.prop, got, c.want)
		}
		dav, FS = oldDav, oldFS
	}
}

// A read after our own write must not carry the old entity tag: the server
// changed it and the If-Match would fail (ESTALE) until the next stat.
func TestOwnWriteDropsTheStaleETag(t *testing.T) {
	f, _ := newFakeDavForWrite(t)
	_ = f
	root := &Node{Inode: 1, Child: map[string]*Node{}}
	nf := root.addNode(Dnode{Name: "f", Size: 100, ETag: `"v1"`}, true)
	if err := nf.Write(context.Background(), &fuse.WriteRequest{Offset: 100, Data: []byte("y")}, &fuse.WriteResponse{}); err != nil {
		t.Fatal(err)
	}
	nf.Lock()
	got := nf.ETag
	nf.Unlock()
	if got != "" {
		t.Errorf("ETag after our own Write = %q, want none", got)
	}
	nf.Lock()
	nf.ETag = `"v2"`
	nf.Unlock()
	if err := nf.ftruncate(context.Background(), 500, 0); err != nil {
		t.Fatal(err)
	}
	nf.Lock()
	got = nf.ETag
	nf.Unlock()
	if got != "" {
		t.Errorf("ETag after our own truncate = %q, want none", got)
	}
}

// newFakeDavForWrite: a server that accepts the partial-update PATCH/PUT.
func newFakeDavForWrite(t *testing.T) (*DavClient, *httptest.Server) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	old := dav
	d := testClient(srv.URL, 0)
	d.IsSabre = true
	dav = d
	t.Cleanup(func() { dav = old })
	return d, srv
}
