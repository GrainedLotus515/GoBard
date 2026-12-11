package audio

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"time"
)

// Matroska / WebM EBML element IDs.
const (
	ebmlIDHeader            uint32 = 0x1A45DFA3
	ebmlIDSegment           uint32 = 0x18538067
	ebmlIDSeekHead          uint32 = 0x114D9B74
	ebmlIDSeek              uint32 = 0x4DBB
	ebmlIDSeekID            uint32 = 0x53AB
	ebmlIDSeekPosition      uint32 = 0x53AC
	ebmlIDInfo              uint32 = 0x1549A966
	ebmlIDTimestampScale    uint32 = 0x2AD7B1
	ebmlIDTracks            uint32 = 0x1654AE6B
	ebmlIDTrackEntry        uint32 = 0xAE
	ebmlIDTrackNumber       uint32 = 0xD7
	ebmlIDTrackType         uint32 = 0x83
	ebmlIDCodecID           uint32 = 0x86
	ebmlIDCodecPrivate      uint32 = 0x63A2
	ebmlIDCodecDelay        uint32 = 0x56AA
	ebmlIDAudio             uint32 = 0xE1
	ebmlIDSamplingFrequency uint32 = 0xB5
	ebmlIDChannels          uint32 = 0x9F
	ebmlIDCues              uint32 = 0x1C53BB6B
	ebmlIDCuePoint          uint32 = 0xBB
	ebmlIDCueTime           uint32 = 0xB3
	ebmlIDCueTrackPositions uint32 = 0xB7
	ebmlIDCueTrack          uint32 = 0xF7
	ebmlIDCueClusterPos     uint32 = 0xF1
	ebmlIDCluster           uint32 = 0x1F43B675
	ebmlIDClusterTimestamp  uint32 = 0xE7
	ebmlIDSimpleBlock       uint32 = 0xA3
	ebmlIDBlockGroup        uint32 = 0xA0
	ebmlIDBlock             uint32 = 0xA1
)

const ebmlUnknownSize = math.MaxUint64

// webmSource demuxes Opus packets from a Matroska/WebM byte stream or seekable
// file. It supports unknown-size streaming Segments/Clusters, SimpleBlock and
// BlockGroup/Block, all Matroska lacing modes, and indexed Cues / cluster-skip
// seeking on files.
type webmSource struct {
	br              *bufio.Reader
	seeker          io.ReadSeeker // non-nil for seekable files
	closer          io.Closer     // optional owner closer
	pos             int64         // logical stream byte offset
	segStart        int64         // byte offset of Segment data start
	segEnd          int64         // byte offset of Segment end, or -1 if unknown
	cuesPos         int64         // relative offset of Cues inside Segment, or -1
	firstClusterPos int64         // absolute offset of first Cluster header, or -1

	timestampScale uint64 // nanoseconds per tick (default 1_000_000 = 1 ms)
	trackNum       uint64
	head           opusHead
	codecDelay     time.Duration

	// Current Cluster parsing state.
	inCluster   bool
	clusterEnd  int64 // -1 if unknown size
	clusterTime uint64
	inBlockGrp  bool
	blockGrpEnd int64

	// Queued frames from laced blocks (unused for normal unlaced Opus blocks).
	lacedBuf    []byte
	lacedOffs   []int
	lacedLens   []int
	lacedIdx    int
	lacedBaseTS time.Duration

	// Scratch buffer for small headers/VINT reads to keep hot path alloc-free.
	scratch [64]byte
}

func openWebMSource(br *bufio.Reader, seeker io.ReadSeeker, closer io.Closer, offset time.Duration) (*webmSource, error) {
	w := &webmSource{
		br:              br,
		seeker:          seeker,
		closer:          closer,
		segEnd:          -1,
		cuesPos:         -1,
		firstClusterPos: -1,
		timestampScale:  1_000_000,
	}
	if err := w.parseHeaders(); err != nil {
		return nil, err
	}
	if offset > 0 && w.seeker != nil {
		if err := w.seekTo(offset); err != nil {
			// Seeking is an optimization; fall back to forward skip if Cues fail.
			if _, seekErr := w.seeker.Seek(w.segStart, io.SeekStart); seekErr != nil {
				return nil, seekErr
			}
			w.br.Reset(w.seeker)
			w.pos = w.segStart
			w.inCluster = false
			w.inBlockGrp = false
		}
	}
	return w, nil
}

func (w *webmSource) Head() opusHead { return w.head }

func (w *webmSource) Close() error {
	if w.closer != nil {
		return w.closer.Close()
	}
	return nil
}

func (w *webmSource) readByte() (byte, error) {
	b, err := w.br.ReadByte()
	if err != nil {
		return 0, err
	}
	w.pos++
	return b, nil
}

func (w *webmSource) readFull(dst []byte) error {
	n, err := io.ReadFull(w.br, dst)
	w.pos += int64(n)
	return err
}

func (w *webmSource) discard(n int64) error {
	if n <= 0 {
		return nil
	}
	if w.seeker != nil && n > int64(w.br.Buffered()) {
		target := w.pos + n
		if _, err := w.seeker.Seek(target, io.SeekStart); err != nil {
			return err
		}
		w.br.Reset(w.seeker)
		w.pos = target
		return nil
	}
	for n > 0 {
		step := int(min(n, 64<<10))
		skipped, err := w.br.Discard(step)
		w.pos += int64(skipped)
		n -= int64(skipped)
		if err != nil {
			return err
		}
	}
	return nil
}

func (w *webmSource) readElementID() (uint32, error) {
	first, err := w.readByte()
	if err != nil {
		return 0, err
	}
	if first == 0 {
		return 0, errUnsupportedContainer
	}
	var length int
	switch {
	case first&0x80 != 0:
		length = 1
	case first&0x40 != 0:
		length = 2
	case first&0x20 != 0:
		length = 3
	case first&0x10 != 0:
		length = 4
	default:
		return 0, errUnsupportedContainer
	}
	id := uint32(first)
	for i := 1; i < length; i++ {
		b, err := w.readByte()
		if err != nil {
			return 0, err
		}
		id = (id << 8) | uint32(b)
	}
	return id, nil
}

func (w *webmSource) readVINT() (uint64, error) {
	first, err := w.readByte()
	if err != nil {
		return 0, err
	}
	if first == 0 {
		return 0, errUnsupportedContainer
	}
	var length int
	var mask byte
	for i := range 8 {
		bit := byte(0x80 >> i)
		if first&bit != 0 {
			length = i + 1
			mask = bit - 1
			break
		}
	}
	if length == 0 {
		return 0, errUnsupportedContainer
	}
	val := uint64(first & mask)
	allOnes := uint64(mask)
	for i := 1; i < length; i++ {
		b, err := w.readByte()
		if err != nil {
			return 0, err
		}
		val = (val << 8) | uint64(b)
		allOnes = (allOnes << 8) | 0xFF
	}
	if val == allOnes {
		return ebmlUnknownSize, nil
	}
	return val, nil
}

// boundedEnd validates an EBML element size and computes w.pos + size without
// overflowing int64 or exceeding limit (when limit >= 0).
func (w *webmSource) boundedEnd(size uint64, limit int64) (int64, bool) {
	if size == ebmlUnknownSize || w.pos < 0 {
		return 0, false
	}
	maxRemain := math.MaxInt64 - w.pos
	if limit >= 0 {
		if limit < w.pos {
			return 0, false
		}
		maxRemain = limit - w.pos
	}
	// #nosec G115 -- maxRemain >= 0, so conversion to uint64 is lossless.
	if size > uint64(maxRemain) {
		return 0, false
	}
	// #nosec G115 -- size <= uint64(maxRemain) <= math.MaxInt64.
	return w.pos + int64(size), true
}

func (w *webmSource) discardBounded(size, maxBytes uint64) error {
	if size == ebmlUnknownSize || size > maxBytes {
		return errUnsupportedContainer
	}
	// #nosec G115 -- maxBytes is bounded well below math.MaxInt64.
	return w.discard(int64(size))
}

func (w *webmSource) readUint(size uint64) (uint64, error) {
	if size > 8 {
		return 0, errUnsupportedContainer
	}
	if size == 0 {
		return 0, nil
	}
	buf := w.scratch[:size]
	if err := w.readFull(buf); err != nil {
		return 0, err
	}
	var v uint64
	for _, b := range buf {
		v = (v << 8) | uint64(b)
	}
	return v, nil
}

func (w *webmSource) readFloat(size uint64) (float64, error) {
	switch size {
	case 4:
		buf := w.scratch[:4]
		if err := w.readFull(buf); err != nil {
			return 0, err
		}
		return float64(math.Float32frombits(binary.BigEndian.Uint32(buf))), nil
	case 8:
		buf := w.scratch[:8]
		if err := w.readFull(buf); err != nil {
			return 0, err
		}
		return math.Float64frombits(binary.BigEndian.Uint64(buf)), nil
	default:
		return 0, errUnsupportedContainer
	}
}

func (w *webmSource) parseHeaders() error {
	// 1. EBML header.
	id, err := w.readElementID()
	if err != nil || id != ebmlIDHeader {
		return errUnsupportedContainer
	}
	size, err := w.readVINT()
	if err != nil || w.discardBounded(size, maxDemuxHeader) != nil {
		return errUnsupportedContainer
	}

	// 2. Segment.
	id, err = w.readElementID()
	if err != nil || id != ebmlIDSegment {
		return errUnsupportedContainer
	}
	segSize, err := w.readVINT()
	if err != nil {
		return errUnsupportedContainer
	}
	w.segStart = w.pos
	if segEnd, ok := w.boundedEnd(segSize, -1); ok {
		w.segEnd = segEnd
	}

	// 3. Scan top-level Segment children until the first Cluster.
	var foundTrack bool
	for w.segEnd < 0 || w.pos < w.segEnd {
		elemPos := w.pos
		elemID, err := w.readElementID()
		if err != nil {
			return errUnsupportedContainer
		}
		elemSize, err := w.readVINT()
		if err != nil {
			return errUnsupportedContainer
		}
		if elemID == ebmlIDCluster {
			w.firstClusterPos = elemPos
		}
		done, err := w.parseTopLevelHeader(elemID, elemSize, &foundTrack)
		if err != nil {
			return err
		}
		if done {
			return nil
		}
	}
	return errUnsupportedContainer
}

func (w *webmSource) parseTopLevelHeader(elemID uint32, elemSize uint64, foundTrack *bool) (bool, error) {
	switch elemID {
	case ebmlIDSeekHead:
		end, ok := w.boundedEnd(elemSize, -1)
		if !ok || elemSize > maxDemuxHeader {
			return false, errUnsupportedContainer
		}
		return false, w.parseSeekHead(end)
	case ebmlIDInfo:
		end, ok := w.boundedEnd(elemSize, -1)
		if !ok || elemSize > maxDemuxHeader {
			return false, errUnsupportedContainer
		}
		return false, w.parseInfo(end)
	case ebmlIDTracks:
		end, ok := w.boundedEnd(elemSize, -1)
		if !ok || elemSize > maxDemuxHeader {
			return false, errUnsupportedContainer
		}
		found, err := w.parseTracks(end)
		if err != nil {
			return false, err
		}
		*foundTrack = *foundTrack || found
		return false, nil
	case ebmlIDCluster:
		if !*foundTrack {
			return false, errUnsupportedContainer
		}
		if err := w.enterCluster(elemSize); err != nil {
			return false, errUnsupportedContainer
		}
		return true, nil
	default:
		if err := w.discardBounded(elemSize, 1<<30); err != nil {
			return false, errUnsupportedContainer
		}
		return false, nil
	}
}

func (w *webmSource) enterCluster(size uint64) error {
	w.inCluster = true
	w.clusterTime = 0
	if size == ebmlUnknownSize {
		w.clusterEnd = -1
		return nil
	}
	end, ok := w.boundedEnd(size, -1)
	if !ok {
		return errors.New("cluster size overflow")
	}
	w.clusterEnd = end
	return nil
}

func (w *webmSource) parseSeekHead(end int64) error {
	for w.pos < end {
		id, err := w.readElementID()
		if err != nil {
			return errUnsupportedContainer
		}
		size, err := w.readVINT()
		elemEnd, ok := w.boundedEnd(size, end)
		if err != nil || !ok {
			return errUnsupportedContainer
		}
		if id != ebmlIDSeek {
			if err := w.discard(elemEnd - w.pos); err != nil {
				return errUnsupportedContainer
			}
			continue
		}
		if err := w.parseSeekEntry(elemEnd); err != nil {
			return err
		}
	}
	return nil
}

func (w *webmSource) parseSeekEntry(elemEnd int64) error {
	var targetID uint32
	var targetPos int64 = -1
	for w.pos < elemEnd {
		subID, err := w.readElementID()
		if err != nil {
			return errUnsupportedContainer
		}
		subSize, err := w.readVINT()
		subEnd, ok := w.boundedEnd(subSize, elemEnd)
		if err != nil || !ok {
			return errUnsupportedContainer
		}
		switch subID {
		case ebmlIDSeekID:
			v, err := w.readUint(subSize)
			if err != nil {
				return err
			}
			// #nosec G115 -- EBML SeekID is at most 4 bytes.
			targetID = uint32(v)
		case ebmlIDSeekPosition:
			v, err := w.readUint(subSize)
			if err != nil || v > math.MaxInt64 {
				return errUnsupportedContainer
			}
			targetPos = int64(v)
		default:
			if err := w.discard(subEnd - w.pos); err != nil {
				return errUnsupportedContainer
			}
		}
	}
	if targetID == ebmlIDCues && targetPos >= 0 {
		w.cuesPos = targetPos
	}
	return nil
}

func (w *webmSource) parseInfo(end int64) error {
	for w.pos < end {
		id, err := w.readElementID()
		if err != nil {
			return errUnsupportedContainer
		}
		size, err := w.readVINT()
		elemEnd, ok := w.boundedEnd(size, end)
		if err != nil || !ok {
			return errUnsupportedContainer
		}
		if id == ebmlIDTimestampScale {
			scale, err := w.readUint(size)
			if err != nil || scale == 0 {
				return errUnsupportedContainer
			}
			w.timestampScale = scale
		} else if err := w.discard(elemEnd - w.pos); err != nil {
			return errUnsupportedContainer
		}
	}
	return nil
}

type webmTrackMeta struct {
	trackNum   uint64
	trackType  uint64
	codecID    string
	codecPriv  []byte
	codecDelay uint64
	sampleRate float64
	channels   uint64
}

func (w *webmSource) parseTracks(end int64) (bool, error) {
	found := false
	for w.pos < end {
		id, err := w.readElementID()
		if err != nil {
			return false, errUnsupportedContainer
		}
		size, err := w.readVINT()
		entryEnd, ok := w.boundedEnd(size, end)
		if err != nil || !ok {
			return false, errUnsupportedContainer
		}
		if id != ebmlIDTrackEntry {
			if err := w.discard(entryEnd - w.pos); err != nil {
				return false, errUnsupportedContainer
			}
			continue
		}
		meta, err := w.parseTrackEntry(entryEnd)
		if err != nil {
			return false, err
		}
		if !found && w.selectOpusTrack(meta) {
			found = true
		}
	}
	return found, nil
}

func (w *webmSource) parseTrackEntry(entryEnd int64) (webmTrackMeta, error) {
	var meta webmTrackMeta
	for w.pos < entryEnd {
		subID, err := w.readElementID()
		if err != nil {
			return meta, errUnsupportedContainer
		}
		subSize, err := w.readVINT()
		subEnd, ok := w.boundedEnd(subSize, entryEnd)
		if err != nil || !ok {
			return meta, errUnsupportedContainer
		}
		if err := w.parseTrackField(subID, subSize, subEnd, &meta); err != nil {
			return meta, err
		}
	}
	return meta, nil
}

func (w *webmSource) parseTrackField(subID uint32, subSize uint64, subEnd int64, meta *webmTrackMeta) error {
	var err error
	switch subID {
	case ebmlIDTrackNumber:
		meta.trackNum, err = w.readUint(subSize)
		return err
	case ebmlIDTrackType:
		meta.trackType, err = w.readUint(subSize)
		return err
	case ebmlIDCodecID:
		if subSize > 64 {
			return w.discard(subEnd - w.pos)
		}
		buf := w.scratch[:subSize]
		if err := w.readFull(buf); err != nil {
			return errUnsupportedContainer
		}
		meta.codecID = string(buf)
		return nil
	case ebmlIDCodecPrivate:
		if subSize > 4096 {
			return w.discard(subEnd - w.pos)
		}
		meta.codecPriv = make([]byte, subSize)
		if err := w.readFull(meta.codecPriv); err != nil {
			return errUnsupportedContainer
		}
		return nil
	case ebmlIDCodecDelay:
		meta.codecDelay, err = w.readUint(subSize)
		return err
	case ebmlIDAudio:
		return w.parseTrackAudio(subEnd, meta)
	default:
		if err := w.discard(subEnd - w.pos); err != nil {
			return errUnsupportedContainer
		}
		return nil
	}
}

func (w *webmSource) parseTrackAudio(audioEnd int64, meta *webmTrackMeta) error {
	for w.pos < audioEnd {
		aid, err := w.readElementID()
		if err != nil {
			return errUnsupportedContainer
		}
		asize, err := w.readVINT()
		aend, ok := w.boundedEnd(asize, audioEnd)
		if err != nil || !ok {
			return errUnsupportedContainer
		}
		switch aid {
		case ebmlIDSamplingFrequency:
			meta.sampleRate, err = w.readFloat(asize)
			if err != nil {
				return err
			}
		case ebmlIDChannels:
			meta.channels, err = w.readUint(asize)
			if err != nil {
				return err
			}
		default:
			if err := w.discard(aend - w.pos); err != nil {
				return errUnsupportedContainer
			}
		}
	}
	return nil
}

func (w *webmSource) selectOpusTrack(meta webmTrackMeta) bool {
	if meta.trackType != 2 || meta.codecID != "A_OPUS" || meta.trackNum == 0 {
		return false
	}
	if meta.sampleRate != 0 && meta.sampleRate != opusSampleRate {
		return false
	}
	head := opusHead{channels: 2}
	if len(meta.codecPriv) > 0 {
		parsed, err := parseOpusHead(meta.codecPriv)
		if err != nil {
			return false
		}
		head = parsed
	} else if meta.channels >= 1 && meta.channels <= 2 {
		head.channels = int(meta.channels)
	} else if meta.channels != 0 {
		return false
	}
	w.trackNum = meta.trackNum
	w.head = head
	if meta.codecDelay <= math.MaxInt64 {
		w.codecDelay = time.Duration(meta.codecDelay)
	}
	return true
}

func (w *webmSource) ticksToDuration(ticks int64) time.Duration {
	if ticks <= 0 {
		return 0
	}
	scale := int64(w.timestampScale) // #nosec G115 -- bounded Matroska TimestampScale.
	if scale <= 0 {
		return 0
	}
	if ticks > math.MaxInt64/scale {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(ticks * scale)
}

// seekTo jumps directly to the Cluster preceding offset using Matroska Cues
// when available, or skips Clusters by header size without reading block data.
func (w *webmSource) seekTo(offset time.Duration) error {
	target := max(0, offset-seekPrerollTime)
	if w.cuesPos >= 0 {
		cuesAbs := w.segStart + w.cuesPos
		if err := w.seekAbsolute(cuesAbs); err != nil {
			return err
		}
		bestPos, found, err := w.findCueCluster(target)
		if err == nil && found {
			return w.seekAbsolute(w.segStart + bestPos)
		}
	}
	if w.firstClusterPos >= 0 {
		return w.seekByClusterHeaders(target)
	}
	return errors.New("cues unavailable")
}

func (w *webmSource) seekAbsolute(abs int64) error {
	if _, err := w.seeker.Seek(abs, io.SeekStart); err != nil {
		return err
	}
	w.br.Reset(w.seeker)
	w.pos = abs
	w.inCluster = false
	w.inBlockGrp = false
	return nil
}

// seekByClusterHeaders walks only Cluster headers and their Timestamp child,
// jumping over Cluster payloads via Seek so cue-less files never read preceding
// audio packets on a late seek. Uses a tiny 64-byte reader during header hops
// so each Cluster peek does not over-read 8 KiB of audio payload.
func (w *webmSource) seekByClusterHeaders(target time.Duration) error {
	origBR := w.br
	w.br = bufio.NewReaderSize(w.seeker, 64)
	defer func() { w.br = origBR }()

	if err := w.seekAbsolute(w.firstClusterPos); err != nil {
		return err
	}
	prevPos := w.firstClusterPos
	for w.segEnd < 0 || w.pos < w.segEnd {
		elemPos := w.pos
		id, size, err := w.readNextElementHeader()
		if err != nil {
			break
		}
		if id != ebmlIDCluster {
			if err := w.discardBounded(size, 1<<30); err != nil {
				break
			}
			continue
		}
		clusterEnd, ok := w.boundedEnd(size, w.segEnd)
		if !ok {
			// Unknown-size Cluster cannot be jumped by size.
			w.br = origBR
			return w.seekAbsolute(prevPos)
		}
		clusterTS, hasTS, err := w.peekClusterTimestamp(clusterEnd)
		if err != nil {
			break
		}
		if hasTS && clusterTS > target {
			w.br = origBR
			return w.seekAbsolute(prevPos)
		}
		prevPos = elemPos
		if w.pos < clusterEnd {
			if err := w.discard(clusterEnd - w.pos); err != nil {
				break
			}
		}
	}
	w.br = origBR
	return w.seekAbsolute(prevPos)
}

func (w *webmSource) peekClusterTimestamp(clusterEnd int64) (time.Duration, bool, error) {
	for w.pos < clusterEnd {
		id, err := w.readElementID()
		if err != nil {
			return 0, false, err
		}
		size, err := w.readVINT()
		end, ok := w.boundedEnd(size, clusterEnd)
		if err != nil || !ok {
			return 0, false, errors.New("invalid cluster element")
		}
		if id == ebmlIDClusterTimestamp {
			ts, err := w.readUint(size)
			if err != nil || ts > math.MaxInt64 {
				return 0, false, errors.New("invalid cluster timestamp")
			}
			return w.ticksToDuration(int64(ts)), true, nil
		}
		// Stop before decoding blocks if Timestamp did not precede them.
		if id == ebmlIDSimpleBlock || id == ebmlIDBlockGroup || id == ebmlIDBlock {
			return 0, false, nil
		}
		if err := w.discard(end - w.pos); err != nil {
			return 0, false, err
		}
	}
	return 0, false, nil
}

func (w *webmSource) findCueCluster(target time.Duration) (int64, bool, error) {
	id, err := w.readElementID()
	if err != nil || id != ebmlIDCues {
		return 0, false, errors.New("missing cues element")
	}
	size, err := w.readVINT()
	end, ok := w.boundedEnd(size, -1)
	if err != nil || !ok || size > maxDemuxHeader {
		return 0, false, errors.New("invalid cues size")
	}
	var bestPos int64
	var bestTime time.Duration = -1
	for w.pos < end {
		cid, err := w.readElementID()
		if err != nil {
			return 0, false, err
		}
		csize, err := w.readVINT()
		pointEnd, ok := w.boundedEnd(csize, end)
		if err != nil || !ok {
			return 0, false, errors.New("invalid cue point")
		}
		if cid != ebmlIDCuePoint {
			if err := w.discard(pointEnd - w.pos); err != nil {
				return 0, false, err
			}
			continue
		}
		cueTime, hasTime, clusterPos, err := w.parseCuePoint(pointEnd)
		if err != nil {
			return 0, false, err
		}
		if hasTime && clusterPos >= 0 && cueTime <= math.MaxInt64 {
			ts := w.ticksToDuration(int64(cueTime))
			if ts > target && bestTime >= 0 {
				break
			}
			if ts <= target && ts >= bestTime {
				bestTime = ts
				bestPos = clusterPos
			}
		}
	}
	return bestPos, bestTime >= 0, nil
}

func (w *webmSource) parseCuePoint(pointEnd int64) (cueTime uint64, hasTime bool, clusterPos int64, err error) {
	clusterPos = -1
	for w.pos < pointEnd {
		subID, err := w.readElementID()
		if err != nil {
			return 0, false, -1, err
		}
		subSize, err := w.readVINT()
		subEnd, ok := w.boundedEnd(subSize, pointEnd)
		if err != nil || !ok {
			return 0, false, -1, errors.New("invalid cue field")
		}
		switch subID {
		case ebmlIDCueTime:
			cueTime, err = w.readUint(subSize)
			if err != nil {
				return 0, false, -1, err
			}
			hasTime = true
		case ebmlIDCueTrackPositions:
			track, cpos, err := w.parseCueTrackPositions(subEnd)
			if err != nil {
				return 0, false, -1, err
			}
			if track == w.trackNum && cpos >= 0 {
				clusterPos = cpos
			}
		default:
			if err := w.discard(subEnd - w.pos); err != nil {
				return 0, false, -1, err
			}
		}
	}
	return cueTime, hasTime, clusterPos, nil
}

func (w *webmSource) parseCueTrackPositions(posEnd int64) (track uint64, clusterPos int64, err error) {
	clusterPos = -1
	for w.pos < posEnd {
		pid, err := w.readElementID()
		if err != nil {
			return 0, -1, err
		}
		psize, err := w.readVINT()
		pend, ok := w.boundedEnd(psize, posEnd)
		if err != nil || !ok {
			return 0, -1, errors.New("invalid cue position")
		}
		switch pid {
		case ebmlIDCueTrack:
			track, err = w.readUint(psize)
			if err != nil {
				return 0, -1, err
			}
		case ebmlIDCueClusterPos:
			v, err := w.readUint(psize)
			if err != nil || v > math.MaxInt64 {
				return 0, -1, errors.New("invalid cue cluster pos")
			}
			clusterPos = int64(v)
		default:
			if err := w.discard(pend - w.pos); err != nil {
				return 0, -1, err
			}
		}
	}
	return track, clusterPos, nil
}

func (w *webmSource) NextPacket(ctx context.Context, dst []byte) (int, time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if w.lacedIdx < len(w.lacedLens) {
		return w.popLaced(dst)
	}
	for {
		if err := ctx.Err(); err != nil {
			return 0, 0, err
		}
		w.updateContainerBounds()
		if w.segEnd >= 0 && w.pos >= w.segEnd {
			return 0, 0, io.EOF
		}

		id, size, err := w.readNextElementHeader()
		if err != nil {
			return 0, 0, err
		}

		// A new top-level element terminates an unknown-size Cluster.
		if w.inCluster && isTopLevelSegmentChild(id) {
			w.inCluster = false
			w.inBlockGrp = false
		}

		if !w.inCluster {
			if err := w.advanceOutsideCluster(id, size); err != nil {
				return 0, 0, err
			}
			continue
		}

		n, pts, emitted, err := w.handleClusterElement(id, size, dst)
		if err != nil {
			return 0, 0, err
		}
		if emitted {
			return n, pts, nil
		}
	}
}

func (w *webmSource) updateContainerBounds() {
	if w.inBlockGrp && w.pos >= w.blockGrpEnd {
		w.inBlockGrp = false
	}
	if w.inCluster && w.clusterEnd >= 0 && w.pos >= w.clusterEnd {
		w.inCluster = false
	}
}

func (w *webmSource) readNextElementHeader() (uint32, uint64, error) {
	id, err := w.readElementID()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return 0, 0, io.EOF
		}
		return 0, 0, err
	}
	size, err := w.readVINT()
	if err != nil {
		return 0, 0, err
	}
	return id, size, nil
}

func isTopLevelSegmentChild(id uint32) bool {
	return id == ebmlIDCluster || id == ebmlIDCues || id == ebmlIDSeekHead || id == ebmlIDInfo || id == ebmlIDTracks
}

func (w *webmSource) advanceOutsideCluster(id uint32, size uint64) error {
	if id == ebmlIDCluster {
		return w.enterCluster(size)
	}
	if size == ebmlUnknownSize || size > 1<<30 {
		return io.EOF
	}
	err := w.discardBounded(size, 1<<30)
	if errors.Is(err, io.EOF) {
		return io.EOF
	}
	return err
}

func (w *webmSource) handleClusterElement(id uint32, size uint64, dst []byte) (int, time.Duration, bool, error) {
	switch id {
	case ebmlIDClusterTimestamp:
		ts, err := w.readUint(size)
		if err != nil {
			return 0, 0, false, err
		}
		w.clusterTime = ts
		return 0, 0, false, nil
	case ebmlIDBlockGroup:
		end, ok := w.boundedEnd(size, -1)
		if !ok || size > maxDemuxHeader {
			return 0, 0, false, errors.New("invalid block group")
		}
		w.inBlockGrp = true
		w.blockGrpEnd = end
		return 0, 0, false, nil
	case ebmlIDSimpleBlock, ebmlIDBlock:
		if size == ebmlUnknownSize || size > maxDemuxPacket {
			return 0, 0, false, errors.New("invalid WebM block size")
		}
		// #nosec G115 -- size <= maxDemuxPacket (64 KiB).
		return w.readBlock(int64(size), dst)
	default:
		if err := w.discardBounded(size, 1<<30); err != nil {
			if errors.Is(err, errUnsupportedContainer) {
				return 0, 0, false, errors.New("invalid WebM element size")
			}
			return 0, 0, false, err
		}
		return 0, 0, false, nil
	}
}

func (w *webmSource) readBlock(blockSize int64, dst []byte) (int, time.Duration, bool, error) {
	start := w.pos
	end := start + blockSize
	track, err := w.readVINT()
	if err != nil {
		return 0, 0, false, err
	}
	if w.pos+3 > end {
		return 0, 0, false, errors.New("truncated WebM block header")
	}
	hdr := w.scratch[:3]
	if err := w.readFull(hdr); err != nil {
		return 0, 0, false, err
	}
	if track != w.trackNum {
		if err := w.discard(end - w.pos); err != nil {
			return 0, 0, false, err
		}
		return 0, 0, false, nil
	}
	// #nosec G115 -- Matroska block relative timestamp is signed big-endian int16.
	relTS := int64(int16(binary.BigEndian.Uint16(hdr[0:2])))
	var absTicks int64
	if w.clusterTime <= math.MaxInt64 {
		absTicks = int64(w.clusterTime) + relTS
	}
	pts := w.ticksToDuration(absTicks)
	lacing := (hdr[2] >> 1) & 0x03
	remaining := end - w.pos
	if remaining <= 0 {
		return 0, 0, false, nil
	}

	// Fast unlaced path (almost all YouTube/FFmpeg WebM Opus blocks): read
	// payload straight into caller's packet buffer with zero allocation.
	if lacing == 0 {
		if remaining > int64(len(dst)) {
			return 0, 0, false, io.ErrShortBuffer
		}
		if err := w.readFull(dst[:remaining]); err != nil {
			return 0, 0, false, err
		}
		return int(remaining), pts, true, nil
	}

	// Laced block (Xiph=1, Fixed=2, EBML=3).
	if err := w.readLaced(remaining, lacing, pts); err != nil {
		return 0, 0, false, err
	}
	if w.lacedIdx >= len(w.lacedLens) {
		return 0, 0, false, nil
	}
	n, outPTS, err := w.popLaced(dst)
	return n, outPTS, err == nil, err
}

func (w *webmSource) readLaced(remaining int64, lacing byte, baseTS time.Duration) error {
	if remaining > maxDemuxPacket {
		return errors.New("laced block exceeds budget")
	}
	if cap(w.lacedBuf) < int(remaining) {
		w.lacedBuf = make([]byte, remaining)
	} else {
		w.lacedBuf = w.lacedBuf[:remaining]
	}
	if err := w.readFull(w.lacedBuf); err != nil {
		return err
	}
	data := w.lacedBuf
	if len(data) < 1 {
		return errors.New("empty laced block")
	}
	numFrames := int(data[0]) + 1
	pos := 1
	w.lacedLens = w.lacedLens[:0]
	w.lacedOffs = w.lacedOffs[:0]

	switch lacing {
	case 1: // Xiph lacing
		var sum int
		for i := 0; i < numFrames-1; i++ {
			var fsize int
			for {
				if pos >= len(data) {
					return errors.New("truncated xiph lace")
				}
				b := int(data[pos])
				pos++
				fsize += b
				if b != 255 {
					break
				}
			}
			w.lacedLens = append(w.lacedLens, fsize)
			sum += fsize
		}
		last := len(data) - pos - sum
		if last < 0 {
			return errors.New("invalid xiph lace lengths")
		}
		w.lacedLens = append(w.lacedLens, last)
	case 2: // Fixed-size lacing
		payload := len(data) - pos
		if payload%numFrames != 0 {
			return errors.New("invalid fixed lace size")
		}
		each := payload / numFrames
		for range numFrames {
			w.lacedLens = append(w.lacedLens, each)
		}
	case 3: // EBML lacing
		var sum int
		var prev int64
		for i := 0; i < numFrames-1; i++ {
			v, n, ok := decodeBufVINT(data[pos:])
			if !ok {
				return errors.New("invalid ebml lace")
			}
			pos += n
			var fsize int64
			if i == 0 {
				// #nosec G115 -- bounded by maxDemuxPacket.
				fsize = int64(v)
			} else {
				// Signed VINT delta (Matroska spec §10.3).
				bias := (int64(1) << (7*n - 1)) - 1
				// #nosec G115 -- bounded by maxDemuxPacket.
				fsize = prev + (int64(v) - bias)
			}
			if fsize < 0 || fsize > maxDemuxPacket {
				return errors.New("invalid ebml lace frame size")
			}
			prev = fsize
			w.lacedLens = append(w.lacedLens, int(fsize))
			sum += int(fsize)
		}
		last := len(data) - pos - sum
		if last < 0 {
			return errors.New("invalid ebml lace total")
		}
		w.lacedLens = append(w.lacedLens, last)
	}

	off := pos
	for _, flen := range w.lacedLens {
		if off+flen > len(data) {
			return errors.New("laced frame out of bounds")
		}
		w.lacedOffs = append(w.lacedOffs, off)
		off += flen
	}
	w.lacedIdx = 0
	w.lacedBaseTS = baseTS
	return nil
}

func (w *webmSource) popLaced(dst []byte) (int, time.Duration, error) {
	i := w.lacedIdx
	w.lacedIdx++
	off, flen := w.lacedOffs[i], w.lacedLens[i]
	if flen > len(dst) {
		return 0, 0, io.ErrShortBuffer
	}
	pkt := w.lacedBuf[off : off+flen]
	copy(dst, pkt)
	ts := w.lacedBaseTS
	if samples, ok := opusPacketSamples(pkt); ok {
		w.lacedBaseTS += time.Duration(samples) * time.Second / opusSampleRate
	}
	return flen, ts, nil
}

func decodeBufVINT(buf []byte) (uint64, int, bool) {
	if len(buf) == 0 || buf[0] == 0 {
		return 0, 0, false
	}
	var length int
	var mask byte
	for i := range 8 {
		bit := byte(0x80 >> i)
		if buf[0]&bit != 0 {
			length = i + 1
			mask = bit - 1
			break
		}
	}
	if length == 0 || length > len(buf) {
		return 0, 0, false
	}
	val := uint64(buf[0] & mask)
	for i := 1; i < length; i++ {
		val = (val << 8) | uint64(buf[i])
	}
	return val, length, true
}
