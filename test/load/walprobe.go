package main

import (
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
)

// walState is SQLite's write-ahead log as another process sees it, read
// without taking any lock or running any statement, so observing it cannot
// change what the server's SQLite does. Layouts are from SQLite's wal.c
// (WAL header, WalIndexHdr, WalCkptInfo; https://sqlite.org/walformat.html).
type walState struct {
	// FileBytes is the -wal file's size. SQLite rewinds the log in place, so
	// this is the log's high-water mark.
	FileBytes int64
	// CkptSeq is the WAL header's checkpoint sequence number: it moves each
	// time a writer restarts the log from the beginning, which only happens
	// once a checkpoint copied every frame and no reader still needs them.
	CkptSeq uint32
	// MaxFrame is the last valid frame in the log (the live log length);
	// Backfill is how many of those a checkpoint has copied into the
	// database. MaxFrame - Backfill is the checkpoint's backlog.
	MaxFrame, Backfill uint32
}

// readWAL reads <db>-wal's header and <db>-shm's index header and checkpoint
// info. A missing -wal or -shm gives a zero state (the log was never opened
// or was removed at close).
func readWAL(db string) (walState, error) {
	var s walState
	wal, err := os.Open(db + "-wal")
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	defer func() { _ = wal.Close() }() // read-only
	st, err := wal.Stat()
	if err != nil {
		return s, err
	}
	s.FileBytes = st.Size()
	var hdr [32]byte
	if _, err := io.ReadFull(wal, hdr[:]); err == nil {
		s.CkptSeq = binary.BigEndian.Uint32(hdr[12:16])
	} else if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return s, err
	}

	shm, err := os.Open(db + "-shm")
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	defer func() { _ = shm.Close() }() // read-only
	// The wal-index is in the host's byte order; every platform the load test
	// runs on is little-endian. Bytes 0-47 are the first copy of
	// WalIndexHdr (mxFrame at 16); WalCkptInfo starts at 96 with nBackfill.
	var idx [100]byte
	if _, err := io.ReadFull(shm, idx[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return s, nil
		}
		return s, err
	}
	le := binary.LittleEndian
	s.MaxFrame = le.Uint32(idx[16:20])
	s.Backfill = le.Uint32(idx[96:100])
	return s, nil
}
