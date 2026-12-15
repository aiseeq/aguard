package main

import (
	"io/fs"
	"syscall"
	"time"
)

type fileTimes struct {
	uid   int
	mtime time.Time
}

func statTimes(fi fs.FileInfo) (fileTimes, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileTimes{}, false
	}
	return fileTimes{
		uid:   int(st.Uid),
		mtime: time.Unix(st.Mtim.Sec, st.Mtim.Nsec),
	}, true
}
