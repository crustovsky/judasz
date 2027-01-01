package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"slices"
)

// A clip is written as the stream arrives, so it is a fragmented MP4: a short
// header, then one small piece per frame, with no index and no length
// anywhere. A player that wants to know the length or to seek has to read
// through the whole file first, which is what an iPhone does. defragment
// rewrites such a file as an ordinary MP4: the header with a full index, then
// the same frames, untouched.

var (
	be        = binary.BigEndian
	errBadMP4 = errors.New("not an MP4 this program understands")
)

// mp4track collects one track's samples from all the pieces.
type mp4track struct {
	id, timescale            uint32
	defDur, defSize, defFlag uint32 // the header's defaults for a sample

	durs, sizes []uint32
	shifts      []int32 // composition time minus decode time
	keys        []uint32
	chunkFirst  []int   // each chunk's first sample, counted from 0
	chunkAt     []int64 // each chunk's place in the new file's data
	time        uint64  // decode time after the last sample
	shifted     bool
}

// mp4run is a stretch of the old file that is copied as it is.
type mp4run struct{ at, n int64 }

type defragger struct {
	size    int64 // of the old file
	movieTS uint32
	tracks  []*mp4track
	runs    []mp4run
	total   int64     // bytes of samples so far
	last    *mp4track // owner of the chunk being filled
}

// defragment writes the fragmented MP4 src as an ordinary one to dst. It
// reports false, and writes nothing, if src is not fragmented. A piece that
// was cut off while being written is left out.
func defragment(src, dst string) (changed bool, err error) {
	in, err := os.Open(src)
	if err != nil {
		return false, err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return false, err
	}
	d := &defragger{size: info.Size()}
	var ftyp, moov []byte
scan:
	for at := int64(0); at+8 <= d.size; {
		var head [16]byte
		if _, err := in.ReadAt(head[:8], at); err != nil {
			return false, err
		}
		n, typ := int64(be.Uint32(head[:])), string(head[4:8])
		switch n {
		case 0:
			n = d.size - at
		case 1:
			if _, err := in.ReadAt(head[8:], at); err != nil {
				break scan
			}
			n = int64(be.Uint64(head[8:]))
		}
		if n < 8 {
			return false, errBadMP4
		}
		if typ == "ftyp" || typ == "moov" || typ == "moof" {
			if at+n > d.size {
				break // cut off
			}
			if n > 64<<20 {
				return false, errBadMP4
			}
			box := make([]byte, n)
			if _, err := in.ReadAt(box, at); err != nil {
				return false, err
			}
			switch typ {
			case "ftyp":
				ftyp = box
			case "moov":
				moov = box
				err = d.header(box[8:])
			case "moof":
				var whole bool
				if whole, err = d.piece(at, box[8:]); !whole && err == nil {
					break scan
				}
			}
			if err != nil {
				return false, err
			}
		}
		at += n
	}
	if len(d.runs) == 0 {
		return false, nil
	}

	// The index holds each chunk's place in the file, which depends on the
	// size of the header, which holds the index: build it twice.
	head, err := d.moov(moov[8:], 0)
	if err != nil {
		return false, err
	}
	head, _ = d.moov(moov[8:], int64(len(ftyp)+len(head))+16)

	out, err := os.Create(dst)
	if err != nil {
		return false, err
	}
	defer func() {
		if err != nil {
			out.Close()
			os.Remove(dst)
		}
	}()
	w := bufio.NewWriterSize(out, 1<<20)
	w.Write(ftyp)
	w.Write(head)
	// The data, with a 64-bit size: a long clip is more than 4 GB.
	w.Write(be.AppendUint64(append(be.AppendUint32(nil, 1), "mdat"...), uint64(d.total)+16))
	for _, r := range d.runs {
		if _, err = io.Copy(w, io.NewSectionReader(in, r.at, r.n)); err != nil {
			return false, err
		}
	}
	if err = w.Flush(); err != nil {
		return false, err
	}
	if err = out.Close(); err != nil {
		return false, err
	}
	return true, nil
}

// header reads the tracks from the content of the old moov box.
func (d *defragger) header(moov []byte) error {
	return boxes(moov, func(typ string, b []byte) error {
		switch typ {
		case "mvhd":
			d.movieTS = versioned(b, 12)
		case "trak":
			t := &mp4track{}
			d.tracks = append(d.tracks, t)
			return boxes(b, func(typ string, b []byte) error {
				switch typ {
				case "tkhd":
					t.id = versioned(b, 12)
				case "mdia":
					return boxes(b, func(typ string, b []byte) error {
						if typ == "mdhd" {
							t.timescale = versioned(b, 12)
						}
						return nil
					})
				}
				return nil
			})
		case "mvex":
			return boxes(b, func(typ string, b []byte) error {
				f := fields{b: b}
				f.skip(4)
				if t := d.track(f.u32()); typ == "trex" && t != nil {
					f.skip(4)
					t.defDur, t.defSize, t.defFlag = f.u32(), f.u32(), f.u32()
				}
				return nil
			})
		}
		return nil
	})
}

func (d *defragger) track(id uint32) *mp4track {
	for _, t := range d.tracks {
		if t.id == id {
			return t
		}
	}
	return nil
}

// piece reads the samples of one moof box, which starts at offset at in the
// file. whole is false if the file ends before the samples do.
func (d *defragger) piece(at int64, moof []byte) (whole bool, err error) {
	whole = true
	next := at // where the data of a track with no place of its own starts
	err = boxes(moof, func(typ string, b []byte) error {
		if typ != "traf" || !whole {
			return nil
		}
		var (
			t                *mp4track
			base             = next
			dur, size, flags uint32
		)
		return boxes(b, func(typ string, b []byte) error {
			f := fields{b: b}
			switch typ {
			case "tfhd":
				has := f.u32() & 0xffffff
				if t = d.track(f.u32()); t == nil {
					return errBadMP4
				}
				dur, size, flags = t.defDur, t.defSize, t.defFlag
				if has&0x20000 != 0 {
					base = at // counted from this moof
				}
				if has&0x1 != 0 {
					base = int64(f.u64())
				}
				if has&0x2 != 0 {
					f.skip(4)
				}
				if has&0x8 != 0 {
					dur = f.u32()
				}
				if has&0x10 != 0 {
					size = f.u32()
				}
				if has&0x20 != 0 {
					flags = f.u32()
				}
				next = base
			case "tfdt":
				if t == nil {
					return errBadMP4
				}
				start := uint64(0)
				if f.u32()>>24 == 1 {
					start = f.u64()
				} else {
					start = uint64(f.u32())
				}
				// A gap in the stream: the last picture stays that much longer.
				if gap := start - t.time; start > t.time && len(t.durs) > 0 && gap < math.MaxUint32-uint64(t.durs[len(t.durs)-1]) {
					t.durs[len(t.durs)-1] += uint32(gap)
					t.time = start
				}
			case "trun":
				if t == nil {
					return errBadMP4
				}
				has := f.u32() & 0xffffff
				count := f.u32()
				pos := next
				if has&0x1 != 0 {
					pos = base + int64(int32(f.u32()))
				}
				first := flags
				if has&0x4 != 0 {
					first = f.u32()
				}
				for i := range count {
					d1, s1, f1, shift := dur, size, flags, int32(0)
					if has&0x100 != 0 {
						d1 = f.u32()
					}
					if has&0x200 != 0 {
						s1 = f.u32()
					}
					if has&0x400 != 0 {
						f1 = f.u32()
					} else if i == 0 {
						f1 = first
					}
					if has&0x800 != 0 {
						shift = int32(f.u32())
					}
					if f.bad {
						return errBadMP4
					}
					if pos < 0 || pos+int64(s1) > d.size {
						whole = false
						return nil
					}
					d.sample(t, pos, d1, s1, shift, f1&0x10000 == 0)
					pos += int64(s1)
				}
				next = pos
			}
			if f.bad {
				return errBadMP4
			}
			return nil
		})
	})
	return whole, err
}

// sample adds one sample, found at pos in the old file. Samples of one track
// that follow each other share a chunk.
func (d *defragger) sample(t *mp4track, pos int64, dur, size uint32, shift int32, key bool) {
	if d.last != t {
		d.last = t
		t.chunkFirst = append(t.chunkFirst, len(t.sizes))
		t.chunkAt = append(t.chunkAt, d.total)
	}
	if n := len(d.runs); n > 0 && d.runs[n-1].at+d.runs[n-1].n == pos {
		d.runs[n-1].n += int64(size)
	} else {
		d.runs = append(d.runs, mp4run{pos, int64(size)})
	}
	d.total += int64(size)
	t.durs, t.sizes, t.shifts = append(t.durs, dur), append(t.sizes, size), append(t.shifts, shift)
	if key {
		t.keys = append(t.keys, uint32(len(t.sizes)))
	}
	t.time += uint64(dur)
	t.shifted = t.shifted || shift != 0
}

// moov builds the new header from the content of the old one: the same
// description of the tracks, with their lengths and a full index, and without
// the note that pieces follow. data is where the samples start in the new file.
func (d *defragger) moov(old []byte, data int64) ([]byte, error) {
	var movie uint64
	for _, t := range d.tracks {
		if t.timescale == 0 {
			return nil, errBadMP4
		}
		movie = max(movie, t.time*uint64(d.movieTS)/uint64(t.timescale))
	}
	var (
		t       *mp4track
		rebuild func(typ string, b []byte) ([]byte, error)
	)
	rebuild = func(typ string, b []byte) ([]byte, error) {
		switch typ {
		case "mvex":
			return nil, nil
		case "mvhd":
			return lasting(typ, b, 16, movie)
		case "tkhd":
			if t = d.track(versioned(b, 12)); t == nil {
				return nil, errBadMP4
			}
			return lasting(typ, b, 20, t.time*uint64(d.movieTS)/uint64(t.timescale))
		case "mdhd":
			return lasting(typ, b, 16, t.time)
		case "stbl":
			// Keep the description of the samples, write the index anew.
			var stsd []byte
			boxes(b, func(typ string, b []byte) error {
				if typ == "stsd" {
					stsd = box(typ, b)
				}
				return nil
			})
			return box(typ, append([][]byte{stsd}, t.index(data)...)...), nil
		case "moov", "trak", "mdia", "minf":
			var parts [][]byte
			err := boxes(b, func(typ string, b []byte) error {
				part, err := rebuild(typ, b)
				parts = append(parts, part)
				return err
			})
			return box(typ, parts...), err
		}
		return box(typ, b), nil
	}
	return rebuild("moov", old)
}

// index builds a track's tables: how long each sample lasts, which ones a
// player can start from, how big each is and where the chunks are.
func (t *mp4track) index(data int64) [][]byte {
	table := func(typ string, count int, rows ...uint32) []byte {
		b := be.AppendUint32(make([]byte, 4, 8+4*len(rows)), uint32(count))
		for _, v := range rows {
			b = be.AppendUint32(b, v)
		}
		return box(typ, b)
	}
	// Runs of equal values as (count, value).
	runs := func(n int, value func(int) uint32) (rows []uint32) {
		for i := range n {
			if v := value(i); len(rows) > 0 && rows[len(rows)-1] == v {
				rows[len(rows)-2]++
			} else {
				rows = append(rows, 1, v)
			}
		}
		return rows
	}
	stts := runs(len(t.durs), func(i int) uint32 { return t.durs[i] })
	out := [][]byte{table("stts", len(stts)/2, stts...)}
	if t.shifted {
		ctts := runs(len(t.shifts), func(i int) uint32 { return uint32(t.shifts[i]) })
		b := table("ctts", len(ctts)/2, ctts...)
		if slices.ContainsFunc(t.shifts, func(s int32) bool { return s < 0 }) {
			b[8] = 1 // version 1: the shifts have a sign
		}
		out = append(out, b)
	}
	if len(t.keys) < len(t.sizes) {
		out = append(out, table("stss", len(t.keys), t.keys...))
	}
	// Chunks and how many samples each holds: (first chunk, samples, description).
	var stsc []uint32
	for i, first := range t.chunkFirst {
		end := len(t.sizes)
		if i+1 < len(t.chunkFirst) {
			end = t.chunkFirst[i+1]
		}
		if n := uint32(end - first); len(stsc) == 0 || stsc[len(stsc)-2] != n {
			stsc = append(stsc, uint32(i+1), n, 1)
		}
	}
	out = append(out, table("stsc", len(stsc)/3, stsc...))
	out = append(out, table("stsz", 0, append([]uint32{uint32(len(t.sizes))}, t.sizes...)...))
	co64 := be.AppendUint32(make([]byte, 4), uint32(len(t.chunkAt)))
	for _, at := range t.chunkAt {
		co64 = be.AppendUint64(co64, uint64(data+at))
	}
	return append(out, box("co64", co64))
}

// boxes calls fn with the type and content of each box in b.
func boxes(b []byte, fn func(typ string, content []byte) error) error {
	for len(b) > 0 {
		if len(b) < 8 {
			return errBadMP4
		}
		n, head := uint64(be.Uint32(b)), uint64(8)
		switch n {
		case 0:
			n = uint64(len(b))
		case 1:
			if len(b) < 16 {
				return errBadMP4
			}
			n, head = be.Uint64(b[8:]), 16
		}
		if n < head || n > uint64(len(b)) {
			return errBadMP4
		}
		if err := fn(string(b[4:8]), b[head:n]); err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

// box wraps content as a box.
func box(typ string, parts ...[]byte) []byte {
	n := 8
	for _, p := range parts {
		n += len(p)
	}
	b := append(be.AppendUint32(make([]byte, 0, n), uint32(n)), typ...)
	for _, p := range parts {
		b = append(b, p...)
	}
	return b
}

// versioned reads a 32-bit field of a header box. at is its place in version
// 0; version 1 has two 64-bit times before it, 8 bytes more.
func versioned(b []byte, at int) uint32 {
	if len(b) > 0 && b[0] == 1 {
		at += 8
	}
	if len(b) < at+4 {
		return 0
	}
	return be.Uint32(b[at:])
}

// lasting returns a header box with its duration set. at is the duration's
// place in version 0, 32 bits; in version 1 it is 64 bits, 8 bytes further.
func lasting(typ string, b []byte, at int, d uint64) ([]byte, error) {
	b = slices.Clone(b)
	switch {
	case len(b) >= at+16 && b[0] == 1:
		be.PutUint64(b[at+8:], d)
	case len(b) >= at+4 && b[0] == 0 && d <= math.MaxUint32:
		be.PutUint32(b[at:], uint32(d))
	default:
		return nil, errBadMP4
	}
	return box(typ, b), nil
}

// fields reads numbers from a box. Reading past the end sets bad.
type fields struct {
	b   []byte
	bad bool
}

func (f *fields) skip(n int) []byte {
	if len(f.b) < n {
		f.bad, f.b = true, nil
		return make([]byte, n)
	}
	b := f.b[:n]
	f.b = f.b[n:]
	return b
}

func (f *fields) u32() uint32 { return be.Uint32(f.skip(4)) }
func (f *fields) u64() uint64 { return be.Uint64(f.skip(8)) }
