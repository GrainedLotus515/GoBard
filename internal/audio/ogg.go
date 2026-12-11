package audio

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"time"
)

// oggSource demuxes RFC 7845 Opus packets from an Ogg container stream or
// seekable file, supporting O(log N) binary-search granule seeking on files.
type oggSource struct {
	br       *bufio.Reader
	seeker   io.ReadSeeker
	closer   io.Closer
	fileSize int64

	serial uint32
	head   opusHead

	// Current Ogg page state.
	hdr          [27]byte
	segTable     [255]byte
	segCount     int
	segIdx       int
	pageGranule  int64
	pageEOS      bool
	pageStarted  bool
	currentPTS   time.Duration
	dataStartPos int64 // file offset immediately after OpusTags
}

func openOggSource(br *bufio.Reader, seeker io.ReadSeeker, fileSize int64, closer io.Closer, offset time.Duration) (*oggSource, error) {
	o := &oggSource{
		br:       br,
		seeker:   seeker,
		closer:   closer,
		fileSize: fileSize,
	}
	// 1. Read BOS page + OpusHead packet.
	if err := o.readPage(true); err != nil {
		return nil, errUnsupportedContainer
	}
	var headBuf [256]byte
	n, err := o.readRawPacket(headBuf[:])
	if err != nil {
		return nil, errUnsupportedContainer
	}
	head, err := parseOpusHead(headBuf[:n])
	if err != nil {
		return nil, errUnsupportedContainer
	}
	o.head = head

	// 2. Skip OpusTags header packet (bounded to maxDemuxHeader).
	if err := o.skipTagsPacket(); err != nil {
		return nil, errUnsupportedContainer
	}
	if o.seeker != nil {
		if cur, err := o.seeker.Seek(0, io.SeekCurrent); err == nil {
			o.dataStartPos = cur - int64(o.br.Buffered())
		}
	}

	// 3. Binary search on seekable files when offset > 0.
	if offset > 0 && o.seeker != nil && o.fileSize > o.dataStartPos+4096 {
		o.seekTo(offset)
	}
	return o, nil
}

func (o *oggSource) Head() opusHead { return o.head }

func (o *oggSource) Close() error {
	if o.closer != nil {
		return o.closer.Close()
	}
	return nil
}

func (o *oggSource) readPage(bos bool) error {
	for {
		if _, err := io.ReadFull(o.br, o.hdr[:]); err != nil {
			return err
		}
		if o.hdr[0] != 'O' || o.hdr[1] != 'g' || o.hdr[2] != 'g' || o.hdr[3] != 'S' {
			return errors.New("invalid Ogg page capture pattern")
		}
		if o.hdr[4] != 0 {
			return errors.New("unsupported Ogg stream version")
		}
		headerType := o.hdr[5]
		// #nosec G115 -- RFC 3533 granule position is int64 (-1 means unset).
		granule := int64(binary.LittleEndian.Uint64(o.hdr[6:14]))
		serial := binary.LittleEndian.Uint32(o.hdr[14:18])
		segCount := int(o.hdr[26])
		if segCount > 0 {
			if _, err := io.ReadFull(o.br, o.segTable[:segCount]); err != nil {
				return err
			}
		}
		if bos {
			if headerType&0x02 == 0 {
				return errUnsupportedContainer
			}
			o.serial = serial
		} else if serial != o.serial {
			// Skip pages belonging to another logical bitstream (e.g. multiplexed streams).
			var skip int
			for i := range segCount {
				skip += int(o.segTable[i])
			}
			if _, err := o.br.Discard(skip); err != nil {
				return err
			}
			continue
		}
		o.segCount = segCount
		o.segIdx = 0
		o.pageGranule = granule
		o.pageEOS = headerType&0x04 != 0
		o.pageStarted = true
		return nil
	}
}

func (o *oggSource) skipTagsPacket() error {
	var magic [8]byte
	gotMagic := 0
	total := 0
	for {
		if !o.pageStarted || o.segIdx >= o.segCount {
			if err := o.readPage(false); err != nil {
				return err
			}
		}
		segLen := int(o.segTable[o.segIdx])
		o.segIdx++
		total += segLen
		if total > maxDemuxHeader {
			return errors.New("ogg OpusTags exceeds header budget")
		}
		rem := segLen
		if gotMagic < 8 && rem > 0 {
			take := min(8-gotMagic, rem)
			if _, err := io.ReadFull(o.br, magic[gotMagic:gotMagic+take]); err != nil {
				return err
			}
			gotMagic += take
			rem -= take
		}
		if rem > 0 {
			if _, err := o.br.Discard(rem); err != nil {
				return err
			}
		}
		if segLen < 255 {
			if gotMagic < 8 || string(magic[:]) != "OpusTags" {
				return errUnsupportedContainer
			}
			return nil
		}
	}
}

func (o *oggSource) readRawPacket(dst []byte) (int, error) {
	// Fast path: single-segment packet (< 255 bytes) fits directly in dst.
	for {
		if !o.pageStarted || o.segIdx >= o.segCount {
			if o.pageEOS {
				return 0, io.EOF
			}
			if err := o.readPage(false); err != nil {
				return 0, err
			}
			if o.segCount == 0 {
				if o.pageEOS {
					return 0, io.EOF
				}
				continue
			}
		}
		break
	}

	firstLen := int(o.segTable[o.segIdx])
	if firstLen < 255 {
		o.segIdx++
		if firstLen > len(dst) {
			return 0, io.ErrShortBuffer
		}
		if firstLen == 0 {
			return 0, nil
		}
		if _, err := io.ReadFull(o.br, dst[:firstLen]); err != nil {
			return 0, err
		}
		return firstLen, nil
	}

	// Multi-segment packet (or spans across page boundaries): assemble directly
	// into dst up to len(dst), using packetBuf only if larger than dst.
	total := 0
	for {
		segLen := int(o.segTable[o.segIdx])
		o.segIdx++
		if total+segLen > len(dst) {
			return 0, io.ErrShortBuffer
		}
		if segLen > 0 {
			if _, err := io.ReadFull(o.br, dst[total:total+segLen]); err != nil {
				return 0, err
			}
			total += segLen
		}
		if segLen < 255 {
			return total, nil
		}
		for o.segIdx >= o.segCount {
			if o.pageEOS {
				return 0, io.ErrUnexpectedEOF
			}
			if err := o.readPage(false); err != nil {
				return 0, err
			}
		}
	}
}

func (o *oggSource) NextPacket(ctx context.Context, dst []byte) (int, time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	for {
		n, err := o.readRawPacket(dst)
		if err != nil {
			return 0, 0, err
		}
		if n == 0 {
			continue
		}
		pts := o.currentPTS
		if samples, ok := opusPacketSamples(dst[:n]); ok {
			o.currentPTS += time.Duration(samples) * time.Second / opusSampleRate
		}
		return n, pts, nil
	}
}

// seekTo performs an O(log N) binary search over Ogg page granule positions
// on a seekable file so large offsets jump straight to the target page.
func (o *oggSource) seekTo(offset time.Duration) {
	targetDur := max(0, offset-seekPrerollTime)
	targetGranule := int64(targetDur*opusSampleRate/time.Second) + int64(o.head.preSkip)

	lo := o.dataStartPos
	hi := o.fileSize
	var bestOffset = o.dataStartPos
	var bestGranule int64

	var probe [8192]byte
	for range 20 {
		if hi-lo <= int64(len(probe)) {
			break
		}
		mid := lo + (hi-lo)/2
		pageOff, gran, ok := o.findPageNear(mid, probe[:])
		if !ok {
			hi = mid
			continue
		}
		if gran <= targetGranule {
			bestOffset = pageOff
			bestGranule = gran
			lo = pageOff + 27
		} else {
			hi = pageOff
		}
	}

	if _, err := o.seeker.Seek(bestOffset, io.SeekStart); err != nil {
		return
	}
	o.br.Reset(o.seeker)
	o.pageStarted = false
	o.segCount = 0
	o.segIdx = 0
	o.pageEOS = false

	// Read the chosen page to align onto a clean packet start (skip any
	// leading continuation packet that started on the previous page).
	if err := o.readPage(false); err != nil {
		if _, seekErr := o.seeker.Seek(o.dataStartPos, io.SeekStart); seekErr == nil {
			o.br.Reset(o.seeker)
			o.pageStarted = false
		}
		return
	}
	skipBytes := 0
	if o.hdr[5]&0x01 != 0 {
		// Discard continued packet segments at the start of this page.
		for o.segIdx < o.segCount {
			segLen := int(o.segTable[o.segIdx])
			o.segIdx++
			skipBytes += segLen
			if segLen > 0 {
				if _, err := o.br.Discard(segLen); err != nil {
					return
				}
			}
			if segLen < 255 {
				break
			}
		}
	}
	// Compute exact start timestamp of the remaining packets on this page by
	// reading the page payload once, summing actual RFC 6716 packet durations
	// for every packet completing on this page, and rewinding to payload start.
	if bestGranule > 0 && o.pageGranule > int64(o.head.preSkip) {
		if totalSamples, ok := o.measureRemainingPageSamples(bestOffset + 27 + int64(o.segCount) + int64(skipBytes)); ok {
			endSamples := o.pageGranule - int64(o.head.preSkip)
			startSamples := max(0, endSamples-totalSamples)
			o.currentPTS = time.Duration(startSamples) * time.Second / opusSampleRate
		}
	}
}

func (o *oggSource) measureRemainingPageSamples(payloadStart int64) (int64, bool) {
	remBytes := 0
	for i := o.segIdx; i < o.segCount; i++ {
		remBytes += int(o.segTable[i])
	}
	if remBytes <= 0 {
		return 0, true
	}
	pageData := make([]byte, remBytes)
	if _, err := io.ReadFull(o.br, pageData); err != nil {
		return 0, false
	}
	if _, err := o.seeker.Seek(payloadStart, io.SeekStart); err != nil {
		return 0, false
	}
	o.br.Reset(o.seeker)

	var totalSamples int64
	pos := 0
	pktStart := 0
	for i := o.segIdx; i < o.segCount; i++ {
		segLen := int(o.segTable[i])
		pos += segLen
		if segLen < 255 {
			if pos > pktStart {
				if samples, ok := opusPacketSamples(pageData[pktStart:pos]); ok {
					totalSamples += int64(samples)
				}
			}
			pktStart = pos
		}
	}
	return totalSamples, true
}

func (o *oggSource) findPageNear(offset int64, buf []byte) (pageOffset int64, granule int64, ok bool) {
	if _, err := o.seeker.Seek(offset, io.SeekStart); err != nil {
		return 0, 0, false
	}
	n, err := io.ReadFull(o.seeker, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return 0, 0, false
	}
	data := buf[:n]
	search := 0
	for {
		idx := bytes.Index(data[search:], []byte("OggS"))
		if idx < 0 {
			return 0, 0, false
		}
		pos := search + idx
		if pos+27 > len(data) {
			return 0, 0, false
		}
		if data[pos+4] == 0 {
			serial := binary.LittleEndian.Uint32(data[pos+14 : pos+18])
			// #nosec G115 -- RFC 3533 granule position is int64.
			gran := int64(binary.LittleEndian.Uint64(data[pos+6 : pos+14]))
			if serial == o.serial && gran >= 0 {
				return offset + int64(pos), gran, true
			}
		}
		search = pos + 1
	}
}
