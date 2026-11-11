package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"bazil.org/fuse"
)

// countingServer answers PROPFIND with a fixed file and counts them.
func countingServer(t *testing.T) (*DavClient, *int32) {
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PROPFIND" {
			http.Error(w, "unsupported", http.StatusMethodNotAllowed)
			return
		}
		atomic.AddInt32(&n, 1)
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:"><D:response><D:href>%s</D:href><D:propstat><D:prop>
<D:resourcetype/><D:getcontentlength>1234</D:getcontentlength>
<D:getlastmodified>Mon, 02 Jan 2006 15:04:05 GMT</D:getlastmodified>
<D:getetag>35da9-153f</D:getetag></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`, r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	return testClient(srv.URL, 0), &n
}

func openSetup(t *testing.T, statCache time.Duration) (*Node, *int32) {
	oldDav, oldFS, oldTime := dav, FS, statCacheTime
	d, n := countingServer(t)
	dav = d
	FS = &WebdavFS{dirMode: os.ModeDir | 0555, fileMode: 0444, blockSize: 4096}
	statCacheTime = statCache
	t.Cleanup(func() { dav, FS, statCacheTime = oldDav, oldFS, oldTime })
	return &Node{Dnode: Dnode{IsDir: true}, Inode: 1, Child: map[string]*Node{}}, n
}

// The kernel stats a file (Lookup) right before it opens it. Open used to
// send a second PROPFIND for the same file within milliseconds.
func TestOpenSkipsTheStatWhenTheLookupJustDidIt(t *testing.T) {
	root, n := openSetup(t, 10*time.Second)
	ctx := context.Background()
	node, err := root.Lookup(ctx, &fuse.LookupRequest{Name: "f"}, &fuse.LookupResponse{})
	if err != nil {
		t.Fatal(err)
	}
	resp := &fuse.OpenResponse{}
	h, err := node.(*Node).Open(ctx, &fuse.OpenRequest{Flags: fuse.OpenReadOnly}, resp)
	if err != nil || h == nil {
		t.Fatalf("Open: handle=%v err=%v", h, err)
	}
	if got := atomic.LoadInt32(n); got != 1 {
		t.Errorf("Lookup+Open sent %d PROPFINDs, want 1", got)
	}
	if resp.Flags&fuse.OpenKeepCache != 0 {
		t.Error("OpenKeepCache set without having compared against the server")
	}
}

// With an expired stat the old behaviour stays: ask the server and let the
// kernel keep its cache when nothing changed.
func TestOpenStatsWhenTheStatIsStale(t *testing.T) {
	root, n := openSetup(t, 0)
	ctx := context.Background()
	node, err := root.Lookup(ctx, &fuse.LookupRequest{Name: "f"}, &fuse.LookupResponse{})
	if err != nil {
		t.Fatal(err)
	}
	resp := &fuse.OpenResponse{}
	if _, err := node.(*Node).Open(ctx, &fuse.OpenRequest{Flags: fuse.OpenReadOnly}, resp); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(n); got != 2 {
		t.Errorf("Lookup+Open with a stale stat sent %d PROPFINDs, want 2", got)
	}
	if resp.Flags&fuse.OpenKeepCache == 0 {
		t.Error("OpenKeepCache not set although size, mtime and ETag are unchanged")
	}
}
