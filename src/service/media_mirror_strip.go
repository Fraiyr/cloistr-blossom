package service

import (
	"encoding/binary"
	"slices"
)

// stripAnimated copies an animated GIF or WebP without anything that is not
// needed to show it: comments, location and camera data, colour profiles,
// unknown blocks, and whatever follows the end. Frames are copied as they are.
// ok is false when the blocks cannot be followed to the end.
func stripAnimated(data []byte, mime string) (out []byte, ok bool) {
	switch mime {
	case "image/gif":
		return stripGIF(data)
	case "image/webp":
		return stripWebP(data)
	}
	return nil, false
}

// gifLoop are the application blocks that say how often to repeat; every other
// one is metadata (XMP among them) or private to some program.
var gifLoop = []string{"NETSCAPE2.0", "ANIMEXTS1.0"}

func stripGIF(data []byte) ([]byte, bool) {
	if len(data) < 13 {
		return nil, false
	}
	i := 13
	if data[10]&0x80 != 0 {
		i += 3 << (uint(data[10]&0x07) + 1)
	}
	if i > len(data) {
		return nil, false
	}
	out := slices.Clone(data[:i])
	// subBlocks is where the chain of sub-blocks starting at p ends, or -1.
	subBlocks := func(p int) int {
		for p < len(data) {
			n := int(data[p])
			p += 1 + n
			if n == 0 {
				return p
			}
		}
		return -1
	}
	for i < len(data) {
		start, keep := i, false
		switch data[i] {
		case 0x3B: // trailer: nothing after it is part of the picture
			return append(out, 0x3B), true
		case 0x21:
			if i+2 >= len(data) {
				return nil, false
			}
			switch data[i+1] {
			case 0xF9: // graphic control: delay and transparency
				// Its one block is always 4 bytes; a longer chain carries more.
				if i+8 > len(data) || data[i+2] != 4 || data[i+7] != 0 {
					return nil, false
				}
				keep = true
			case 0xFF:
				if data[i+2] == 11 && i+14 <= len(data) && slices.Contains(gifLoop, string(data[i+3:i+14])) {
					// Only the loop count itself: 3, 1, low, high, 0.
					if i+19 <= len(data) && data[i+14] == 3 && data[i+15] == 1 && data[i+18] == 0 {
						keep = true
					}
				}
			}
			i = subBlocks(i + 2)
		case 0x2C:
			if i+10 > len(data) {
				return nil, false
			}
			packed := data[i+9]
			i += 10
			if packed&0x80 != 0 {
				i += 3 << (uint(packed&0x07) + 1)
			}
			keep = true
			i = subBlocks(i + 1) // after the LZW code size
		default:
			return nil, false
		}
		if i < 0 || i > len(data) {
			return nil, false
		}
		if keep {
			out = append(out, data[start:i]...)
		}
	}
	return nil, false // no trailer
}

// stripWebP keeps the header, the loop settings and the frames.
func stripWebP(data []byte) ([]byte, bool) {
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return nil, false
	}
	size := uint64(binary.LittleEndian.Uint32(data[4:])) + 8
	if size < 12 || size > uint64(len(data)) {
		return nil, false
	}
	out := slices.Clone(data[:12])
	frames := 0
	ok := webpChunks(data[12:size], func(id string, body []byte) bool {
		switch id {
		case "VP8X":
			if len(body) != 10 || len(out) != 12 {
				return false
			}
			head := slices.Clone(body)
			head[0] &^= 0x20 | 0x08 | 0x04 // colour profile, EXIF, XMP
			out = appendWebPChunk(out, id, head)
		case "ANIM":
			if len(body) != 6 {
				return false
			}
			out = appendWebPChunk(out, id, body)
		case "ANMF":
			if len(body) < 16 {
				return false
			}
			frame := slices.Clone(body[:16])
			if !webpChunks(body[16:], func(id string, part []byte) bool {
				if id == "ALPH" || id == "VP8 " || id == "VP8L" {
					frame = appendWebPChunk(frame, id, part)
				}
				return true
			}) {
				return false
			}
			frames++
			out = appendWebPChunk(out, id, frame)
		}
		return true
	})
	if !ok || frames == 0 {
		return nil, false
	}
	binary.LittleEndian.PutUint32(out[4:], uint32(len(out)-8))
	return out, true
}

// webpChunks calls each for every chunk in data; false when they do not fit it
// or each said so.
func webpChunks(data []byte, each func(id string, body []byte) bool) bool {
	for len(data) > 0 {
		if len(data) < 8 {
			return false
		}
		n := uint64(binary.LittleEndian.Uint32(data[4:]))
		if 8+n > uint64(len(data)) || !each(string(data[:4]), data[8:8+n]) {
			return false
		}
		data = data[min(8+n+n%2, uint64(len(data))):]
	}
	return true
}

func appendWebPChunk(out []byte, id string, body []byte) []byte {
	out = append(out, id...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(body)))
	out = append(out, body...)
	if len(body)%2 == 1 {
		out = append(out, 0)
	}
	return out
}
