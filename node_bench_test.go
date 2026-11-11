package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"bazil.org/fuse"
)

// Benchmarks for the metadata paths that take the node mutex. They run the
// operations from many goroutines, like FUSE does, against a local PROPFIND
// server. Run with: go test -run xxx -bench Node -benchmem -cpu 1,4,8

func propfindServerB(b *testing.B) *DavClient {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:"><D:response><D:href>%s</D:href><D:propstat><D:prop>
<D:resourcetype/><D:getcontentlength>1234</D:getcontentlength>
<D:getlastmodified>Mon, 02 Jan 2006 15:04:05 GMT</D:getlastmodified>
<D:getetag>"abc"</D:getetag></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`, r.URL.Path)
	}))
	b.Cleanup(srv.Close)
	d := &DavClient{Url: srv.URL, Retries: 0, MaxConns: 64, MaxIdleConns: 64,
		Timeout: 5 * time.Second, IdleTimeout: time.Minute}
	d.davSem = make(davSem, d.MaxConns)
	d.cc = &http.Client{Transport: d.newTransport()}
	return d
}

func benchSetup(b *testing.B, statCache bool) *Node {
	b.Helper()
	oldDav, oldFS, oldTime := dav, FS, statCacheTime
	dav = propfindServerB(b)
	FS = &WebdavFS{dirMode: os.ModeDir | 0555, fileMode: 0444, blockSize: 4096}
	if statCache {
		statCacheTime = 1 << 60 // always fresh: pure in-memory path
	} else {
		statCacheTime = 0 // always stat: network path
	}
	b.Cleanup(func() { dav, FS, statCacheTime = oldDav, oldFS, oldTime })
	return &Node{Dnode: Dnode{IsDir: true}, Inode: 1, Child: map[string]*Node{}}
}

// Lookups served from the stat cache, plus Getattr on a fresh node: no
// network, so this isolates the cost of locking.
func BenchmarkNodeCachedLookupGetattr(b *testing.B) {
	parent := benchSetup(b, true)
	ctx := context.Background()
	const names = 64
	for i := 0; i < names; i++ { // warm up: fill the tree
		n, err := parent.Lookup(ctx, &fuse.LookupRequest{Name: fmt.Sprintf("f%d", i)}, &fuse.LookupResponse{})
		if err != nil {
			b.Fatal(err)
		}
		if err := n.(*Node).Getattr(ctx, &fuse.GetattrRequest{}, &fuse.GetattrResponse{}); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			n, err := parent.Lookup(ctx, &fuse.LookupRequest{Name: fmt.Sprintf("f%d", i%names)}, &fuse.LookupResponse{})
			if err != nil {
				b.Error(err)
				return
			}
			if err := n.(*Node).Getattr(ctx, &fuse.GetattrRequest{}, &fuse.GetattrResponse{}); err != nil {
				b.Error(err)
				return
			}
			i++
		}
	})
}

// Every Lookup goes to the (local) server and adds or refreshes a node.
func BenchmarkNodeUncachedLookup(b *testing.B) {
	parent := benchSetup(b, false)
	ctx := context.Background()
	const names = 64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			_, err := parent.Lookup(ctx, &fuse.LookupRequest{Name: fmt.Sprintf("f%d", i%names)}, &fuse.LookupResponse{})
			if err != nil {
				b.Error(err)
				return
			}
			i++
		}
	})
}
