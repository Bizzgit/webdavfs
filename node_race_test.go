package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"bazil.org/fuse"
)

// propfindServer answers every PROPFIND with a one-entry multistatus for the
// requested path: a regular file for names starting with "f", a collection
// otherwise.
func propfindServer(t *testing.T) *DavClient {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PROPFIND" {
			http.Error(w, "unsupported", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:"><D:response><D:href>%s</D:href><D:propstat><D:prop>
<D:resourcetype/><D:getcontentlength>1234</D:getcontentlength>
<D:getlastmodified>Mon, 02 Jan 2006 15:04:05 GMT</D:getlastmodified>
<D:getetag>"abc"</D:getetag></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`, r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	return testClient(srv.URL, 0)
}

// Regression test for "fatal error: concurrent map writes" seen in production
// (Node.addNode called from Node.Lookup). Lookup, Getattr and Create used to
// touch the parent's Child map without the node mutex while other FUSE
// requests changed it under the mutex. Run with -race; without the fix the
// race detector (or the Go runtime itself) stops the test.
func TestConcurrentLookupAndGetattrKeepTreeConsistent(t *testing.T) {
	oldDav, oldFS, oldTime := dav, FS, statCacheTime
	dav = propfindServer(t)
	FS = &WebdavFS{dirMode: os.ModeDir | 0555, fileMode: 0444, blockSize: 4096}
	statCacheTime = 0 // never serve from the stat cache: every Lookup stats and adds
	t.Cleanup(func() { dav, FS, statCacheTime = oldDav, oldFS, oldTime })

	parent := &Node{
		Dnode: Dnode{IsDir: true},
		Inode: 1,
		Child: map[string]*Node{},
	}
	ctx := context.Background()

	const workers, rounds, names = 16, 60, 40
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				name := fmt.Sprintf("f%d", (w*7+i)%names)
				req := &fuse.LookupRequest{Name: name}
				n, err := parent.Lookup(ctx, req, &fuse.LookupResponse{})
				if err != nil {
					t.Errorf("Lookup(%s): %v", name, err)
					return
				}
				// Getattr on the child and on the parent, in parallel
				// with the other workers' Lookups.
				if err := n.(*Node).Getattr(ctx, &fuse.GetattrRequest{}, &fuse.GetattrResponse{}); err != nil {
					t.Errorf("Getattr(%s): %v", name, err)
					return
				}
				if err := parent.Getattr(ctx, &fuse.GetattrRequest{}, &fuse.GetattrResponse{}); err != nil {
					t.Errorf("Getattr(parent): %v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	parent.Lock()
	defer parent.Unlock()
	if len(parent.Child) != names {
		t.Fatalf("parent has %d children, want %d", len(parent.Child), names)
	}
	for name, c := range parent.Child {
		if c.Name != name {
			t.Errorf("child under %q is named %q", name, c.Name)
		}
		if c.Parent != parent {
			t.Errorf("child %q lost its parent pointer", name)
		}
	}
}

// A child below the root: getPath() walks Name and Parent, which used to be
// read without the mutex while Lookup/Getattr/ReadDirAll replaced the whole
// Dnode (Name, Target, times) of the same node. For the root getPath returns
// early, so the first test above never exercised this.
func TestConcurrentTwoLevelTreeKeepsNamesConsistent(t *testing.T) {
	oldDav, oldFS, oldTime := dav, FS, statCacheTime
	dav = propfindServer(t)
	FS = &WebdavFS{dirMode: os.ModeDir | 0555, fileMode: 0444, blockSize: 4096}
	statCacheTime = 0
	t.Cleanup(func() { dav, FS, statCacheTime = oldDav, oldFS, oldTime })

	root := &Node{Dnode: Dnode{IsDir: true}, Inode: 1, Child: map[string]*Node{}}
	ctx := context.Background()
	root.Lock()
	dir := root.addNode(Dnode{Name: "dir", IsDir: true}, true)
	root.Unlock()

	var wg sync.WaitGroup
	run := func(n int, f func(i int)) {
		for w := 0; w < n; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for i := 0; i < 60; i++ {
					f(w*100 + i)
				}
			}(w)
		}
	}
	run(6, func(i int) { // child lookups call dir.getPath()
		dir.Lookup(ctx, &fuse.LookupRequest{Name: fmt.Sprintf("f%d", i%20)}, &fuse.LookupResponse{})
	})
	run(4, func(i int) { // dir.Getattr replaces dir.Dnode
		dir.Getattr(ctx, &fuse.GetattrRequest{}, &fuse.GetattrResponse{})
	})
	run(4, func(i int) { // root.Lookup("dir") replaces dir.Dnode through addNode
		root.Lookup(ctx, &fuse.LookupRequest{Name: "dir"}, &fuse.LookupResponse{})
	})
	run(2, func(i int) { // listing reads dir.getPath() and adds children
		dir.ReadDirAll(ctx)
	})
	wg.Wait()

	dir.Lock()
	defer dir.Unlock()
	if dir.Name != "dir" {
		t.Errorf("directory lost its name: %q", dir.Name)
	}
	if got := dir.getPath(); got != "/dir" {
		t.Errorf("getPath() = %q, want /dir", got)
	}
}
