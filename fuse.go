
package main

import (
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"strconv"
	"time"

	"golang.org/x/net/context"
	"bazil.org/fuse"
	"bazil.org/fuse/fs"
)

// Cache lifetimes. Variables, not constants, so the statcache= and
// attrtimeout= mount options can change them once at startup.
var (
	// statCacheTime: how long a PROPFIND result is reused before the
	// server is asked again.
	statCacheTime = 1 * time.Second
	// attrValidTime: how long the kernel may keep file attributes.
	attrValidTime = 1 * time.Minute
)

type WebdavFS struct {
	Uid		uint32
	Gid		uint32
	Mode		uint32
	dirMode		os.FileMode
	fileMode	os.FileMode
	blockSize	uint32
	root		*Node
}
var FS *WebdavFS
var dav *DavClient

func attrSet(v fuse.SetattrValid, f fuse.SetattrValid) bool {
	return (v & f) > 0
}

func flagSet(v fuse.OpenFlags, f fuse.OpenFlags) bool {
	return (v & f) > 0
}

func getCMtime(c time.Time, m time.Time) (rc time.Time, rm time.Time) {
	rc = c
	rm = m
	if m.IsZero() {
		rm = time.Now()
	}
	if c.IsZero() {
		rc = rm
	}
	return
}

func NewFS(d *DavClient, config WebdavFS) *WebdavFS {

	if trace(T_FUSE) {
		tPrintf("NewFS %s", tJson(config))
	}

	dav = d
	FS = &config
	FS.root = rootNode

	if FS.Mode == 0 {
		FS.Mode = 0700
	}
	FS.Mode = FS.Mode & 0777
	FS.fileMode = os.FileMode(FS.Mode &^ uint32(0111))

	FS.dirMode = os.FileMode(FS.Mode)
	if FS.dirMode & 0007 > 0 {
		FS.dirMode |= 0001
	}
	if FS.dirMode & 0070 > 0 {
		FS.dirMode |= 0010
	}
	if FS.dirMode & 0700 > 0 {
		FS.dirMode |= 0100
	}
	FS.dirMode |= os.ModeDir

	FS.blockSize = 4096
	if runtime.GOOS == "darwin" {
		// if we set this on osxfuse, _all_ I/O will
		// be limited to FS.blockSize bytes.
		FS.blockSize = 0
	}

	return FS
}

func (fs *WebdavFS) Root() (fs.Node, error) {
	return fs.root, nil
}

func (fs *WebdavFS) Statfs(ctx context.Context, req *fuse.StatfsRequest, resp *fuse.StatfsResponse) (err error) {
	if trace(T_FUSE) {
		tPrintf("%d Statfs()", req.Header.ID)
		defer func() {
			if err != nil {
				tPrintf("%d Statfs(): %v",req.Header.ID,  err)
			} else {
				tPrintf("%d Statfs(): %v", req.Header.ID, resp)
			}
		}()
	}
	wanted := []string{ "quota-available-bytes", "quota-used-bytes" }
	props, err := dav.PropFind(ctx, "/", 0, wanted)
	if err != nil {
		return
	}

	negOne := int64(-1)
	total := uint64(negOne)
	free := uint64(negOne)

	if len(props) == 1 {
		spaceUsed, _ := strconv.ParseUint(props[0].SpaceUsed, 10, 64)
		spaceFree, _ := strconv.ParseUint(props[0].SpaceFree, 10, 64)
		if spaceUsed > 0 || spaceFree > 0 {
			used := (spaceUsed + 4095) / 4096
			free =  (spaceFree + 4095) / 4096
			if free > 0 {
				total = used + free
			}
		}
	}

	data := fuse.StatfsResponse{
		Blocks: total,
		Bfree:	free,
		Bavail:	free,
		Bsize:	4096,
		Frsize:	4096,
		Namelen: 255,
	}
	*resp = data
	return
}

func (nd *Node) Mkdir(ctx context.Context, req *fuse.MkdirRequest) (ret fs.Node, err error) {
	if trace(T_FUSE) {
		tPrintf("%d Mkdir(%s)", req.Header.ID, req.Name)
		defer func() {
			if err != nil {
				tPrintf("%d Mkdir(%s): %v", req.Header.ID, req.Name, err)
			} else {
				tPrintf("%d Mkdir OK", req.Header.ID)
			}
		}()
	}
	if err = nd.incMetaRefThenLock(ctx, req.Header.ID); err != nil {
		nd.Unlock()
		return
	}
	path := joinPath(nd.getPath(), req.Name)
	nd.Unlock()
	err = dav.Mkcol(ctx, addSlash(path))
	nd.Lock()
	if err == nil {
		now := time.Now()
		nn := Dnode{
			Name: req.Name,
			Mtime: now,
			Ctime: now,
			IsDir: true,
		}
		n := nd.addNode(nn, true)
		ret = n
	}
	nd.decMetaRef()
	nd.Unlock()
	return
}

func (nd *Node) Rename(ctx context.Context, req *fuse.RenameRequest, destDir fs.Node) (err error) {
	if trace(T_FUSE) {
		tPrintf("%d Rename(%s, %s)", req.Header.ID, req.OldName, req.NewName)
		defer func() {
			if err != nil {
				tPrintf("%d Rename(%s, %s): %v", req.Header.ID, req.OldName, req.NewName, err)
			} else {
				tPrintf("%d Rename OK", req.Header.ID)
			}
		}()
	}
	var lock1, lock2 *Node
	var oldPath, newPath string
	destNode := destDir.(*Node)
	first := true

	// Check if paths overlap. If so, only lock the
	// shortest path. If not, lock both.
	//
	// Need to do this in a loop, every time checking if this
	// condition still holds after both paths are locked.
	nd.Lock()
	for {
		srcDirPath := nd.getPath()
		dstDirPath := destNode.getPath()
		oldPath = joinPath(srcDirPath, req.OldName)
		newPath = joinPath(dstDirPath, req.NewName)

		var newLock1, newLock2 *Node
		if srcDirPath == dstDirPath {
			newLock1 = nd
		} else if strings.HasPrefix(srcDirPath, dstDirPath) {
			newLock1 = destNode
		} else if strings.HasPrefix(dstDirPath, srcDirPath) {
			newLock1 = nd
		} else {
			newLock1 = nd
			newLock2 = destNode
			// Always take the two in the same order, else A->B and B->A
			// renames wait for each other forever.
			if dstDirPath < srcDirPath {
				newLock1, newLock2 = destNode, nd
			}
		}

		if !first {
			if lock1 == newLock1 && lock2 == newLock2 {
				break
			}
			lock1.decMetaRef()
			if lock2 != nil {
				lock2.decMetaRef()
			}
		}
		first = false

		lock1, lock2 = newLock1, newLock2
		if err = lock1.incMetaRef(ctx, req.Header.ID); err != nil {
			nd.Unlock()
			return
		}
		if lock2 != nil {
			if err = lock2.incMetaRef(ctx, req.Header.ID); err != nil {
				lock1.decMetaRef()
				nd.Unlock()
				return
			}
		}
	}

	isDir := false
	node := nd.getNode(req.OldName)
	if node == nil {
		// don't have the source node cached- need to
		// find out if it's a dir or not, so stat.
		nd.Unlock()
		var dnode Dnode
		dnode, err = dav.Stat(ctx, oldPath)
		isDir = dnode.IsDir
	} else {
		isDir = node.IsDir
		nd.Unlock()
	}

	if err == nil {
		if isDir {
			oldPath = addSlash(oldPath)
			newPath = addSlash(newPath)
		}
		err = dav.Move(ctx, oldPath, newPath)
	}

	nd.Lock()
	if err == nil {
		nd.moveNode(destNode, req.OldName, req.NewName)
	}
	lock1.decMetaRef()
	if lock2 != nil {
		lock2.decMetaRef()
	}
	nd.Unlock()
	return
}

func (nd *Node) Remove(ctx context.Context, req *fuse.RemoveRequest) (err error) {
	if trace(T_FUSE) {
		tPrintf("%d Remove(%s)", req.Header.ID, req.Name)
		defer func() {
			if err != nil {
				tPrintf("%d Remove(%s): %v", req.Header.ID, req.Name, err)
			} else {
				tPrintf("%d Remove OK", req.Header.ID)
			}
		}()
	}
	if err = nd.incMetaRefThenLock(ctx, req.Header.ID); err != nil {
		nd.Unlock()
		return
	}
	path := joinPath(nd.getPath(), req.Name)
	nd.Unlock()
	props, err := dav.PropFindWithRedirect(ctx, path, 1, nil)
	if err == nil {
		if len(props) != 1 {
			if req.Dir {
				err = fuse.Errno(syscall.ENOTEMPTY)
			} else {
				err = fuse.EIO
			}
		}
		if err == nil {
			isDir := false
			if props[0].ResourceType == "collection" {
				isDir = true
			}
			if req.Dir && !isDir {
				err = fuse.Errno(syscall.ENOTDIR)
			}
			if !req.Dir && isDir {
				err = fuse.Errno(syscall.EISDIR)
			}
		}
	}
	if err == nil {
		if req.Dir {
			path = addSlash(path)
		}
		err = dav.Delete(ctx, path)
	}
	nd.Lock()
	if err == nil {
		nd.delNode(req.Name)
	}
	nd.decMetaRef()
	nd.Unlock()
	return
}

func (nd *Node) Attr(ctx context.Context, attr *fuse.Attr) (err error) {
	// should not be called if Getattr exists.
	r := &fuse.GetattrRequest{}
	s := &fuse.GetattrResponse{}
	err = nd.Getattr(ctx, r, s)
	*attr = s.Attr
	return
}

func (nd *Node) Getattr(ctx context.Context, req *fuse.GetattrRequest, resp *fuse.GetattrResponse) (err error) {

	if trace(T_FUSE) {
		tPrintf("%d Getattr(%s)", req.Header.ID, nd.nameLocked())
		defer func() {
			if err != nil {
				tPrintf("%d Getattr(%s): %v", req.Header.ID, nd.nameLocked(), err)
			} else {
				tPrintf("%d Getattr(%s): %v", req.Header.ID, nd.nameLocked(), tJson(resp))
			}
		}()
	}
	if nd.Deleted.Load() {
		err = fuse.Errno(syscall.ESTALE)
		return
	}

	if err = nd.incIoRef(ctx, req.Header.ID); err != nil {
		return
	}

	nd.Lock()
	dnode := nd.Dnode
	fresh := nd.statInfoFresh()
	path := nd.getPath()
	if nd.IsDir {
		path = addSlash(path)
	}
	nd.Unlock()
	if !fresh {
		dnode, err = dav.Stat(ctx, path)
		if err == nil {
			nd.Lock()
			nd.statInfoTouch()
			nd.Unlock()
		}
	}

	if err == nil {

		// The tree (Child maps, Dnode, LastStat) is only touched under
		// the node mutex; invalidateThisNode deletes from maps.
		// Released before decIoRef(), which takes the same mutex.
		nd.Lock()

		// Sanity check.
		if nd.Name != "" && dnode.IsDir != nd.IsDir {
			nd.invalidateThisNode()
			err = fuse.Errno(syscall.ESTALE)
		} else {
			// All well, build fuse.Attr.
			nd.setDnode(dnode)
			mode := FS.fileMode
			ctime, mtime := getCMtime(nd.Ctime, nd.Mtime)
			atime := nd.Atime
			if atime.IsZero() {
				atime = mtime
			}
			if nd.IsDir {
				mode = FS.dirMode
			}
			if nd.IsLink {
				mode = os.ModeSymlink | 0777
			}
			resp.Attr = fuse.Attr{
				Valid: attrValidTime,
				Inode: nd.Inode,
				Size: nd.Size,
				Blocks: (nd.Size + 511) / 512,
				Atime: atime,
				Mtime: mtime,
				Ctime: ctime,
				Crtime: ctime,
				Mode: mode,
				Nlink: 1,
				Uid: FS.Uid,
				Gid: FS.Gid,
				BlockSize: FS.blockSize,
			}
		}
		nd.Unlock()
	}
	nd.decIoRef()
	return
}

func (nd *Node) Lookup(ctx context.Context, req *fuse.LookupRequest, resp *fuse.LookupResponse) (rn fs.Node, err error) {
	if trace(T_FUSE) {
		tPrintf("%d Lookup(%s)", req.Header.ID, req.Name)
		defer func() {
			if err != nil {
				tPrintf("%d Lookup(%s): %v", req.Header.ID, req.Name, err)
			} else {
				tPrintf("%d Lookup(%s): OK", req.Header.ID, req.Name)
			}
		}()
	}
	if err = nd.incIoRef(ctx, req.Header.ID); err != nil {
		return
	}
	defer nd.decIoRef()

	// do we have a recent entry available?
	nd.Lock()
	nn := nd.getNode(req.Name)
	valid := nn != nil && nn.statInfoFresh()
	dirPath := nd.getPath()
	nd.Unlock()
	if valid {
		rn = nn
		return
	}

	// need to call stat
	path := joinPath(dirPath, req.Name)
	dnode, err := dav.Stat(ctx, path)

	if err == nil {
		// The Stat above ran without the lock; addNode writes to the
		// parent's Child map, which every other tree operation guards
		// with the node mutex. Without it two concurrent Lookups on one
		// directory hit "fatal error: concurrent map writes" and the
		// whole mount dies.
		nd.Lock()
		node := nd.addNode(dnode, true)
		nd.Unlock()
		rn = node
	}
	return
}

func (nd *Node) ReadDirAll(ctx context.Context) (dd []fuse.Dirent, err error) {
	if trace(T_FUSE) {
		tPrintf("- ReaddirAll(%s)", nd.nameLocked())
		defer func() {
			if err != nil {
				tPrintf("- ReadDirAll(%s): %v", nd.nameLocked(), err)
			} else {
				tPrintf("- ReadDirAll(%s): %d entries", nd.nameLocked(), len(dd))
			}
		}()
	}
	if err = nd.incIoRef(ctx, 0); err != nil {
		return
	}
	defer nd.decIoRef()

	nd.Lock()
	path := nd.getPath()
	nd.Unlock()
	dirs, err := dav.Readdir(ctx, path, true)
	if err != nil {
		return
	}

	nd.Lock()
	defer nd.Unlock()

	seen := map[string]bool{}
	for _, d := range dirs {
		ino := nd.Inode
		if d.Name != "" && d.Name != "." {
			nn := nd.addNode(d, false)
			ino = nn.Inode
		}

		tp := fuse.DT_File
		if (d.IsDir) {
			tp =fuse.DT_Dir
		}
		if (d.IsLink) {
			tp =fuse.DT_Link
		}
		dd = append(dd, fuse.Dirent{
			Name: d.Name,
			Inode: ino,
			Type: tp,
		})

		seen[d.Name] = true
	}
	for _, x := range nd.Child {
		if !seen[x.Name] {
			x.invalidateThisNode()
		}
	}
	return
}

func (nd *Node) Create(ctx context.Context, req *fuse.CreateRequest, resp *fuse.CreateResponse) (node fs.Node, handle fs.Handle, err error) {
	if err = nd.incMetaRefThenLock(ctx, req.Header.ID); err != nil {
		nd.Unlock()
		return
	}
	path := nd.getPath()
	nd.Unlock()
	trunc := flagSet(req.Flags, fuse.OpenTruncate)
	read  := req.Flags.IsReadWrite() || req.Flags.IsReadOnly()
	write := req.Flags.IsReadWrite() || req.Flags.IsWriteOnly()
	excl  := flagSet(req.Flags, fuse.OpenExclusive)
	if trace(T_FUSE) {
		tPrintf("%d Create(%s): trunc=%v read=%v write=%v excl=%v",
			req.Header.ID, req.Name, trunc, read, write, excl)
		defer func() {
			if err != nil {
				tPrintf("%d Create(%s): %v", req.Header.ID, req.Name, err)
			} else {
				tPrintf("%d Create(%s): OK", req.Header.ID, req.Name)
			}
		}()
	}
	path = joinPath(path, req.Name)
	created := false
	if trunc {
		// A simple put with no body creates and truncates the
		// file if it's not there.
		created, err = dav.Put(ctx, path, []byte{}, true, excl)
	} else {
		// A Put-Range at offset 0 with an empty body
		// creates the file if not present, but doesn't
		// truncate it.
		created, err = dav.PutRange(ctx, path, []byte{}, 0, true, excl)
	}
	if err == nil && excl && !created {
		err = fuse.EEXIST
	}
	if err == nil {
		// Assign to the named result: ":=" here used to shadow err, so a
		// failed Stat after a successful PUT returned (nil, nil) to the kernel.
		var dnode Dnode
		dnode, err = dav.Stat(ctx, path)
		nd.Lock()
		if err == nil {
			n := nd.addNode(dnode, true)
			node = n
			handle = n
		} else {
			nd.invalidateNode(req.Name)
		}
		nd.Unlock()
	}
	nd.Lock()
	nd.decMetaRef()
	nd.Unlock()
	return
}


func (nd *Node) Forget() {
	if trace(T_FUSE) {
		tPrintf("Forget(%s)", nd.nameLocked())
	}
	// The kernel only calls Forget() once its own refcount for this node
	// hits zero, so a non-zero RefCount here should never happen. A
	// non-empty Child map is a different story and is expected in normal
	// operation: ReadDirAll populates Child speculatively (InUse=false)
	// for every entry it sees, independent of whether the kernel ever
	// actually looked each one up - so the kernel can legitimately forget
	// a directory while our own (more eager) cache still lists children
	// it never pinned. forgetNode() drops the whole (now unreachable)
	// subtree either way; nothing leaks, GC reclaims it.
	nd.Lock()
	ioRef, metaRef := nd.RefCount[RefIO], nd.RefCount[RefMeta]
	numChildren := len(nd.Child)
	name := nd.Name
	nd.forgetNode()
	nd.Unlock()

	// Log after releasing the lock, never while holding it: tPrintf()
	// can block (see traceOpts's comment on traceChan), and a stalled
	// log call must never be able to hold the single global filesystem
	// mutex hostage for every other FUSE operation.
	if ioRef != 0 || metaRef != 0 {
		tPrintf("Forget(%s): WARNING refcount not zero (io=%d meta=%d)",
			name, ioRef, metaRef)
	}
	// Expected and frequent (see above), so only with -T fuse: with a trace
	// file but no trace options (tracefile=) the unconditional messages
	// reach the file, and this one would make it grow without bound.
	if numChildren != 0 && trace(T_FUSE) {
		tPrintf("Forget(%s): %d children still present (expected under speculative caching, see comment above)",
			name, numChildren)
	}
}

func (nd *Node) ftruncate(ctx context.Context, size uint64, id fuse.RequestID) (err error) {
	defer atomic.AddUint64(&nd.gen, 1)
	atomic.AddUint64(&nd.gen, 1)
	if err = nd.incMetaRefThenLock(ctx, id); err != nil {
		nd.Unlock()
		return
	}
	path := nd.getPath()
	curSize := nd.Size
	nd.Unlock()
	if size == 0 {
		if curSize > 0 {
			_, err = dav.Put(ctx, path, []byte{}, false, false)
		}
	} else if size > curSize {
		_, err = dav.PutRange(ctx, path, []byte{0}, int64(size - 1), false, false)
	} else if size != curSize {
		err = fuse.ERANGE
	}
	nd.Lock()
	if err == nil {
		nd.Size= size
		nd.ETag = "" // changed by our own write; see Write
	}
	nd.decMetaRef()
	nd.Unlock()
	return
}

func (nd *Node) Setattr(ctx context.Context, req *fuse.SetattrRequest, resp *fuse.SetattrResponse) (err error) {
	if trace(T_FUSE) {
		tPrintf("%d Setattr(%s, %s)", req.Header.ID, nd.nameLocked(), tJson(req))
		defer func() {
			if err != nil {
				tPrintf("%d Setattr(%s): %v", req.Header.ID, nd.nameLocked(), err)
			} else {
				tPrintf("%d Setattr(%s): OK", req.Header.ID, nd.nameLocked())
			}
		}()
	}
	if nd.Deleted.Load() {
		err = fuse.Errno(syscall.ESTALE)
		return
	}
	invalid := fuse.SetattrMode | fuse. SetattrUid | fuse.SetattrGid |
		fuse.SetattrBkuptime | fuse.SetattrCrtime | fuse.SetattrChgtime |
		fuse.SetattrFlags | fuse.SetattrHandle
	v := req.Valid
	if attrSet(v, invalid) {
		if trace(T_FUSE) {
			tPrintf("%d Setattr(%s): invalid attributes (mode %d, invalid %d)",
				req.Header.ID, nd.nameLocked(), v, invalid)
		}
		return fuse.EPERM
	}

	if attrSet(v, fuse.SetattrSize) {
		err = nd.ftruncate(ctx, req.Size, req.Header.ID)
		if err != nil {
			return
		}
	}

	nd.Lock()
	defer nd.Unlock()

	// fake setting mtime if it is roughly unchanged.
	if attrSet(v, fuse.SetattrMtime) {
		if nd.LastStat.Add(time.Second).Before(time.Now()) ||
		   req.Mtime.Before(nd.Mtime.Add(-500 * time.Millisecond)) ||
		   req.Mtime.After(nd.Mtime.Add(500 * time.Millisecond)) {
			return fuse.EPERM
		}
	}
	// atime .. we allow it, but it's not saved.
	if attrSet(v, fuse.SetattrAtime) {
		nd.Atime = req.Atime
	}

	if attrSet(v, fuse.SetattrLockOwner) {
		// we ignore this for now, it's for mandatory locking
		// http://www.mail-archive.com/git-commits-head@vger.kernel.org/msg27852.html
	}

	mode := FS.fileMode
	if nd.IsDir {
		mode = FS.dirMode
	}
	if nd.IsLink {
		mode = os.ModeSymlink | 0777
	}
	ctime, mtime := getCMtime(nd.Ctime, nd.Mtime)
	atime := nd.Atime
	if atime.IsZero() {
		atime = mtime
	}
	attr := fuse.Attr{
		Valid: attrValidTime,
		Inode: nd.Inode,
		Size:	nd.Size,
		Blocks:	nd.Size / 512,
		Atime: atime,
		Mtime: mtime,
		Ctime: ctime,
		Crtime: ctime,
		Mode: mode,
		Nlink: 1,
		Uid: FS.Uid,
		Gid: FS.Gid,
		BlockSize: 4096,
	}
	resp.Attr = attr
	return
}

func (nf *Node) Readlink(ctx context.Context, req *fuse.ReadlinkRequest) (string, error) {
	nf.Lock()
	defer nf.Unlock()
	if !nf.IsLink {
		return "", fuse.Errno(syscall.EINVAL)
	}
	return nf.Target, nil
}

func (nf *Node) Fsync(ctx context.Context, req *fuse.FsyncRequest) (err error) {
	if trace(T_FUSE) {
		tPrintf("%d Fsync(%s)", req.Header.ID, nf.nameLocked())
		defer func() {
			if err != nil {
				tPrintf("%d Fsync(%s): %v", req.Header.ID, nf.nameLocked(), err)
			}
		}()
	}
	if nf.Deleted.Load() {
		err = fuse.Errno(syscall.ESTALE)
		return
	}
	return nil
}

// Read is used for handles that are not plain file handles (a file that was
// just created); it reads without the read buffer. Opened files get a
// fileHandle, see Open.
func (nf *Node) Read(ctx context.Context, req *fuse.ReadRequest, resp *fuse.ReadResponse) (err error) {
	return nf.read(ctx, req, resp, nil)
}

// fileHandle is an open file. The read buffer lives here and not on the
// Node: the stream position and the buffered blocks belong to one reader,
// and two readers of one file (a player and a scanner) must not disturb
// each other or each other's close.
type fileHandle struct {
	*Node
	ra *raState
}

func (h *fileHandle) Read(ctx context.Context, req *fuse.ReadRequest, resp *fuse.ReadResponse) error {
	return h.Node.read(ctx, req, resp, h.ra)
}

// Release is called when this handle is closed.
func (h *fileHandle) Release(ctx context.Context, req *fuse.ReleaseRequest) error {
	h.ra.close()
	return nil
}

func (nf *Node) read(ctx context.Context, req *fuse.ReadRequest, resp *fuse.ReadResponse, ra *raState) (err error) {
	if trace(T_FUSE) {
		tPrintf("%d Read(%s, %d, %d)", req.Header.ID, nf.nameLocked(), req.Offset, req.Size)
		defer func() {
			if err != nil {
				tPrintf("%d Read(%s): %v", req.Header.ID, nf.nameLocked(), err)
			} else {
				tPrintf("%d Read(%s): %d bytes", req.Header.ID, nf.nameLocked(), len(resp.Data))
			}
		}()
	}
	if nf.Deleted.Load() {
		err = fuse.Errno(syscall.ESTALE)
		return
	}
	if err = nf.incIoRef(ctx, req.Header.ID); err != nil {
		return
	}
	defer nf.decIoRef()
	if ra != nil {
		statReads.Add(1)
		defer func() {
			if err != nil {
				statReadErrors.Add(1)
			}
		}()
	}
	for attempt := 0; ; attempt++ {
		nf.Lock()
		ver := raVer{size: nf.Size, mtime: nf.Mtime, etag: nf.ETag, gen: atomic.LoadUint64(&nf.gen)}
		path := nf.getPath()
		nf.Unlock()
		toRead := int64(ver.size) - req.Offset
		if toRead <= 0 {
			resp.Data = []byte{}
			return
		}
		if toRead > int64(req.Size) {
			toRead = int64(req.Size)
		}
		var data []byte
		if ra != nil {
			data, err = nf.readAhead(ctx, ra, path, req.Offset, int(toRead), ver)
		} else {
			data, err = nf.rangeIf(ctx, path, req.Offset, int(toRead), ver.etag)
		}
		if err == nil {
			resp.Data = data
			return
		}
		// Renamed while we were reading: the old path is gone, the node
		// is not. Once more with the new path. Removed: say so.
		nf.Lock()
		deleted, moved := nf.Deleted.Load(), nf.getPath() != path
		nf.Unlock()
		if deleted {
			return fuse.Errno(syscall.ESTALE)
		}
		if !moved || attempt > 0 {
			return
		}
	}
}

func (nf *Node) Write(ctx context.Context, req *fuse.WriteRequest, resp *fuse.WriteResponse) (err error) {
	if trace(T_FUSE) {
		tPrintf("%d Write(%s, %d, %d)", req.Header.ID, nf.nameLocked(), req.Offset, len(req.Data))
		defer func() {
			if err != nil {
				tPrintf("%d Write(%s): %v", req.Header.ID, nf.nameLocked(), err)
			} else {
				tPrintf("%d Write(%s): %d bytes", req.Header.ID, nf.nameLocked(), len(req.Data))
			}
		}()
	}
	if nf.Deleted.Load() {
		err = fuse.Errno(syscall.ESTALE)
		return
	}
	if len(req.Data) == 0 {
		resp.Size = 0
		return
	}
	if err = nf.incIoRef(ctx, req.Header.ID); err != nil {
		return
	}
	atomic.AddUint64(&nf.gen, 1)
	nf.Lock()
	path := nf.getPath()
	nf.Unlock()
	_, err = dav.PutRange(ctx, path, req.Data, req.Offset, false, false)
	atomic.AddUint64(&nf.gen, 1)
	if err == nil {
		resp.Size = len(req.Data)
		sz := uint64(req.Offset) + uint64(len(req.Data))
		nf.Lock()
		if sz > nf.Size {
			nf.Size = sz
		}
		// Our own write changed the entity tag on the server. Keeping the
		// old one would make the next read fail its If-Match (412, ESTALE)
		// until a Getattr refreshed it. No tag means no If-Match.
		nf.ETag = ""
		nf.Unlock()
	}
	nf.decIoRef()
	return
}

func (nf *Node) Open(ctx context.Context, req *fuse.OpenRequest, resp *fuse.OpenResponse) (handle fs.Handle, err error) {
	trunc := flagSet(req.Flags, fuse.OpenTruncate)
	read  := req.Flags.IsReadWrite() || req.Flags.IsReadOnly()
	write := req.Flags.IsReadWrite() || req.Flags.IsWriteOnly()

	if trace(T_FUSE) {
		tPrintf("%d Open(%s): trunc=%v read=%v write=%v", req.Header.ID, nf.nameLocked(), trunc, read, write)
		defer func() {
			if err != nil {
				tPrintf("%d Open(%s): %v", req.Header.ID, nf.nameLocked(), err)
			} else {
				tPrintf("%d Open(%s): OK", req.Header.ID, nf.nameLocked())
			}
		}()
	}
	nf.Lock()
	isDir := nf.IsDir
	nf.Unlock()
	if isDir {
		handle = nf
		return
	}

	if err = nf.incIoRef(ctx, req.Header.ID); err != nil {
		return
	}
	nf.Lock()
	path := nf.getPath()
	fresh := nf.statInfoFresh()
	nf.Unlock()

	// A Lookup or Getattr stat'ed this file moments ago (the kernel does
	// one just before every open): asking the server again costs a full
	// round trip, 50 to 300 ms before the first byte of every film, for
	// nothing. Whether the kernel's page cache is still valid cannot be
	// decided then, so OpenKeepCache stays unset: the kernel drops its
	// cache, which is the safe default. Reads still carry If-Match.
	if !fresh {
		// See if kernel cache is still valid.
		var dnode Dnode
		dnode, err = dav.Stat(ctx, path)
		if err == nil {
			nf.Lock()
			// Compare before taking over the new values; the other way round
			// the answer was always "unchanged".
			unchanged := dnode.Size == nf.Size && dnode.Mtime.Equal(nf.Mtime) && dnode.ETag == nf.ETag
			nf.setDnode(dnode)
			nf.statInfoTouch()
			if unchanged {
				resp.Flags = fuse.OpenKeepCache
			}
			nf.Unlock()
		}
	}
	if err == nil {
		// This is actually not called, truncating is
		// done by calling Setattr with 0 size.
		if trunc {
			_, err = dav.Put(ctx, path, []byte{}, false, false)
			if err == nil {
				nf.Lock()
				nf.Size = 0
				nf.Unlock()
			}
		}
	}

	nf.decIoRef()
	if err == nil {
		handle = &fileHandle{Node: nf, ra: newRaState()}
	}
	return
}

