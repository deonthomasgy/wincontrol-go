package main

import (
	"encoding/binary"
	"errors"
	"io"
)

// FFmpeg's MP4 muxer holds each frame until the next one arrives, which would
// delay the last frame before a pause. FFmpeg writes FLV instead, which leaves
// with each frame, and the fragments browsers need are built here.

// One video tick. Every frame sent takes the same time on the media timeline,
// however long the desktop stayed unchanged before it.
const mp4Timescale = 90000

func be32(values ...uint32) []byte {
	out := make([]byte, 0, 4*len(values))
	for _, value := range values {
		out = binary.BigEndian.AppendUint32(out, value)
	}
	return out
}

func mp4Box(kind string, parts ...[]byte) []byte {
	size := 8
	for _, part := range parts {
		size += len(part)
	}
	out := append(be32(uint32(size)), kind...)
	for _, part := range parts {
		out = append(out, part...)
	}
	return out
}

// The initialization segment for one H.264 track of unknown duration.
// avcC is the decoder configuration record from the FLV sequence header.
func mp4Init(avcC []byte, width, height int) []byte {
	matrix := be32(0x10000, 0, 0, 0, 0x10000, 0, 0, 0, 0x40000000)
	sample := mp4Box("avc1",
		[]byte{0, 0, 0, 0, 0, 0, 0, 1}, make([]byte, 16),
		[]byte{byte(width >> 8), byte(width), byte(height >> 8), byte(height)},
		be32(0x480000, 0x480000, 0), []byte{0, 1}, make([]byte, 32), []byte{0, 24, 0xff, 0xff},
		mp4Box("avcC", avcC))
	tables := mp4Box("stbl",
		mp4Box("stsd", be32(0, 1), sample),
		mp4Box("stts", be32(0, 0)), mp4Box("stsc", be32(0, 0)),
		mp4Box("stsz", be32(0, 0, 0)), mp4Box("stco", be32(0, 0)))
	media := mp4Box("mdia",
		mp4Box("mdhd", be32(0, 0, 0, mp4Timescale, 0), []byte{0x55, 0xc4, 0, 0}),
		mp4Box("hdlr", be32(0, 0), []byte("vide"), make([]byte, 12), []byte("VideoHandler\x00")),
		mp4Box("minf",
			mp4Box("vmhd", be32(1), make([]byte, 8)),
			mp4Box("dinf", mp4Box("dref", be32(0, 1), mp4Box("url ", be32(1)))),
			tables))
	track := mp4Box("trak",
		mp4Box("tkhd", be32(3, 0, 0, 1, 0, 0), make([]byte, 16), matrix, be32(uint32(width)<<16, uint32(height)<<16)),
		media)
	return append(
		mp4Box("ftyp", []byte("isom"), be32(0x200), []byte("isomiso6avc1mp41")),
		mp4Box("moov",
			mp4Box("mvhd", be32(0, 0, 0, mp4Timescale, 0, 0x10000), []byte{1, 0, 0, 0}, make([]byte, 8), matrix, make([]byte, 24), be32(2)),
			track,
			mp4Box("mvex", mp4Box("trex", be32(0, 1, 1, 0, 0, 0))))...)
}

// One frame as a media segment: a movie fragment and its sample data.
func mp4Fragment(sequence uint32, time uint64, duration uint32, key bool, sample []byte) []byte {
	// Sample flags: a keyframe depends on no other frame; any other frame
	// depends on earlier ones and is not a sync sample.
	flags := uint32(0x01010000)
	if key {
		flags = 0x02000000
	}
	// The sample data starts after the 100-byte moof and the mdat header.
	const dataOffset = 8 + 16 + 8 + 16 + 20 + 32 + 8
	moof := mp4Box("moof",
		mp4Box("mfhd", be32(0, sequence)),
		mp4Box("traf",
			mp4Box("tfhd", be32(0x020000, 1)),
			mp4Box("tfdt", be32(0x01000000, uint32(time>>32), uint32(time))),
			mp4Box("trun", be32(0x000701, 1, dataOffset, duration, uint32(len(sample)), flags))))
	out := make([]byte, 0, len(moof)+8+len(sample))
	out = append(out, moof...)
	out = append(out, be32(uint32(8+len(sample)))...)
	out = append(out, "mdat"...)
	return append(out, sample...)
}

func flvHeader(r io.Reader) error {
	var header [13]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return err
	}
	if string(header[:3]) != "FLV" {
		return errors.New("FFmpeg did not write FLV video")
	}
	return nil
}

// Reads the next H.264 tag. kind 0 carries the decoder configuration record,
// kind 1 one frame as length-prefixed NAL units.
func flvVideo(r io.Reader) (kind byte, key bool, data []byte, err error) {
	for {
		var tag [11]byte
		if _, err = io.ReadFull(r, tag[:]); err != nil {
			return
		}
		size := int(tag[1])<<16 | int(tag[2])<<8 | int(tag[3])
		// The tag's own length follows its body.
		body := make([]byte, size+4)
		if _, err = io.ReadFull(r, body); err != nil {
			return
		}
		if tag[0]&0x1f == 9 && size >= 5 && body[0]&0x0f == 7 {
			return body[1], body[0]>>4 == 1, body[5:size], nil
		}
	}
}
