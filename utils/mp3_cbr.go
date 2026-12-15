package utils

import (
	"io"
	"os"
)

// MP3 frame bitrates in kbit/s by [MPEG-1][layer III] and [MPEG-2/2.5][layer III].
var (
	mp3Bitrates1 = [16]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
	mp3Bitrates2 = [16]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}
	mp3Rates     = [4][3]int{{11025, 12000, 8000}, {}, {22050, 24000, 16000}, {44100, 48000, 32000}}
)

const (
	// mp3SampleChunk is read at each sample point; ~25 frames at 320 kbit/s.
	mp3SampleChunk = 32 << 10
	// mp3SamplePoints spread the chunks over the file, so a VBR file with a
	// quiet, constant-rate intro still shows a second bitrate.
	mp3SamplePoints = 16
)

// mp3Frame is a decoded layer III frame header.
type mp3Frame struct {
	version, rate, kbps, size int
}

func parseMP3Frame(h []byte) (mp3Frame, bool) {
	if len(h) < 4 || h[0] != 0xFF || h[1]&0xE0 != 0xE0 {
		return mp3Frame{}, false
	}
	version, layer := int(h[1]>>3&3), h[1]>>1&3
	bi, ri, pad := h[2]>>4, h[2]>>2&3, int(h[2]>>1&1)
	if version == 1 || layer != 1 || ri == 3 {
		return mp3Frame{}, false
	}
	kbps := mp3Bitrates2[bi]
	samples := 72
	if version == 3 {
		kbps, samples = mp3Bitrates1[bi], 144
	}
	if kbps == 0 {
		// Free format or invalid: no bitrate to compare.
		return mp3Frame{}, false
	}
	rate := mp3Rates[version][ri]
	return mp3Frame{version: version, rate: rate, kbps: kbps, size: samples*kbps*1000/rate + pad}, true
}

// mp3ConstantBitrate reports whether every sampled frame of the MP3 in r has
// one bitrate. FFmpeg's bitrate-guessed duration is then exact, as for a CBR
// file without a Xing/Info header. It reads at most mp3SamplePoints chunks,
// not the whole file.
func mp3ConstantBitrate(r io.ReaderAt, size int64) bool {
	kbps, frames := 0, 0
	buf := make([]byte, mp3SampleChunk)
	for i := range int64(mp3SamplePoints) {
		n, err := r.ReadAt(buf, size*i/mp3SamplePoints)
		if n == 0 && err != nil {
			return false
		}
		for _, f := range mp3ChunkFrames(buf[:n]) {
			switch {
			case kbps == 0:
				kbps = f.kbps
			case f.kbps != kbps:
				return false
			}
			frames++
		}
	}
	// A few frames prove nothing; a damaged file keeps the copy.
	return frames >= 2*mp3SamplePoints
}

// mp3ChunkFrames returns the frames of the first chain of at least three
// consecutive headers in b; a lone sync word in audio data is no frame.
func mp3ChunkFrames(b []byte) []mp3Frame {
	for start := range b {
		var chain []mp3Frame
		for i := start; ; {
			f, ok := parseMP3Frame(b[i:])
			if !ok || len(chain) > 0 && (f.version != chain[0].version || f.rate != chain[0].rate) {
				break
			}
			chain = append(chain, f)
			if i+f.size+4 > len(b) {
				break
			}
			i += f.size
		}
		if len(chain) >= 3 {
			return chain
		}
	}
	return nil
}

// mp3FileConstantBitrate is mp3ConstantBitrate for a local path or file.
func mp3FileConstantBitrate(path string, file *os.File) bool {
	if file == nil {
		f, err := os.Open(path)
		if err != nil {
			return false
		}
		defer f.Close()
		file = f
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return mp3ConstantBitrate(file, info.Size())
}
