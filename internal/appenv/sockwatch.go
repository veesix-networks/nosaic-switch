// SPDX-License-Identifier: Apache-2.0

package appenv

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"syscall"
)

// A granted socket is bind mounted into the container, and a bind mount holds
// the file that was at the path when it was made. A server that restarts
// unlinks its socket and binds a new one: the path on the switch then leads to
// the new server, and the one in the container to a socket nobody listens on,
// for as long as the container lives. watchSockets is how the supervisor finds
// out, so that it can start the application again with the new socket.

// watchSockets sends the path of the first of socks that is made again, and
// stops when done is closed. It is told by the kernel: nothing is polled, and
// nothing is compared, since a filesystem gives the new socket the inode
// number of the one just removed.
func watchSockets(socks []string, done <-chan struct{}) <-chan string {
	out := make(chan string, 1)
	if len(socks) == 0 {
		return out
	}
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		return out
	}
	granted := map[string]bool{}
	dirs := map[int32]string{}
	for _, s := range socks {
		granted[s] = true
		wd, err := syscall.InotifyAddWatch(fd, filepath.Dir(s), syscall.IN_CREATE|syscall.IN_MOVED_TO)
		if err == nil {
			dirs[int32(wd)] = filepath.Dir(s)
		}
	}
	f := os.NewFile(uintptr(fd), "inotify")
	go func() {
		<-done
		f.Close()
	}()
	go func() {
		const head = syscall.SizeofInotifyEvent
		buf := make([]byte, 4096)
		for {
			n, err := f.Read(buf)
			if err != nil {
				return
			}
			for off := 0; off+head <= n; {
				wd := int32(binary.NativeEndian.Uint32(buf[off:]))
				l := int(binary.NativeEndian.Uint32(buf[off+12:]))
				name := buf[off+head : off+head+l]
				off += head + l
				for i, c := range name {
					if c == 0 {
						name = name[:i]
						break
					}
				}
				if path := filepath.Join(dirs[wd], string(name)); granted[path] {
					out <- path
					return
				}
			}
		}
	}()
	return out
}
