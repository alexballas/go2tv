package airplay

import (
	"crypto/cipher"
	"encoding/binary"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

// AudioSession input: interleaved signed 16-bit little-endian PCM.
const (
	AudioSampleRate = 44100
	AudioChannels   = 2
)

const (
	audioFrameBytes = 2 * AudioChannels
	// audioSPF is the frames per packet, one ALAC frame.
	audioSPF         = 352
	audioPacketBytes = audioSPF * audioFrameBytes

	rtpHeaderLen = 12
	// audioNonceLen is the nonce counter trailing each audio packet.
	audioNonceLen = 8
	// syncPacketLen is a sync packet: header, rtp now, NTP time, next rtp.
	syncPacketLen = 20
)

// alacFrame packs interleaved stereo s16le PCM as an uncompressed ALAC frame:
// a 23 bit header (channels-1, no size, not compressed), every sample as 16
// big-endian bits, then the 3 bit end tag.
func alacFrame(pcm []byte) []byte {
	n := len(pcm) / 2
	w := bitWriter{buf: make([]byte, 0, (23+16*n+3+7)/8)}
	w.write(AudioChannels-1, 3)
	w.write(0, 4+8+4) // element instance tag, unused, partial frame
	w.write(0, 1)     // no sample count in the header
	w.write(0, 2)     // no extra shift
	w.write(1, 1)     // not compressed
	for i := range n {
		w.write(uint32(binary.LittleEndian.Uint16(pcm[2*i:])), 16)
	}
	w.write(7, 3) // end tag
	return w.buf
}

// bitWriter appends values MSB first.
type bitWriter struct {
	buf  []byte
	bits int
}

func (w *bitWriter) write(v uint32, n int) {
	for i := n - 1; i >= 0; i-- {
		if w.bits%8 == 0 {
			w.buf = append(w.buf, 0)
		}
		if v>>uint(i)&1 == 1 {
			w.buf[len(w.buf)-1] |= 0x80 >> uint(w.bits%8)
		}
		w.bits++
	}
}

// sealAudio builds an audio packet: the RTP header in clear, the payload
// sealed with header bytes 4..12 (rtptime, ssrc) as AAD, then the nonce
// counter the receiver opens it with.
func sealAudio(aead cipher.AEAD, seq uint16, rtp, ssrc uint32, marker bool, nonce uint64, payload []byte) []byte {
	pkt := make([]byte, rtpHeaderLen, rtpHeaderLen+len(payload)+aead.Overhead()+audioNonceLen)
	pkt[0] = 0x80
	pkt[1] = 0x60 // payload type 96
	if marker {
		pkt[1] |= 0x80
	}
	binary.BigEndian.PutUint16(pkt[2:], seq)
	binary.BigEndian.PutUint32(pkt[4:], rtp)
	binary.BigEndian.PutUint32(pkt[8:], ssrc)
	n := make([]byte, chacha20poly1305.NonceSize)
	binary.LittleEndian.PutUint64(n[4:], nonce)
	pkt = aead.Seal(pkt, n, payload, pkt[4:rtpHeaderLen])
	return append(pkt, n[4:]...)
}

// syncPacket tells the receiver that rtp-ahead plays at now and rtp is the
// next packet sent. first marks the sync of a (re)started stream.
func syncPacket(first bool, rtp, ahead uint32, now time.Time) []byte {
	p := make([]byte, syncPacketLen)
	p[0] = 0x80
	if first {
		p[0] = 0x90
	}
	p[1], p[2], p[3] = 0xd4, 0x00, 0x07
	binary.BigEndian.PutUint32(p[4:], rtp-ahead)
	sec, frac := ntpTime(now)
	binary.BigEndian.PutUint32(p[8:], sec)
	binary.BigEndian.PutUint32(p[12:], frac)
	binary.BigEndian.PutUint32(p[16:], rtp)
	return p
}

// parseResend reads a retransmit request: count packets from seq.
func parseResend(p []byte) (seq, count uint16, ok bool) {
	if len(p) < 8 || p[1]&0x7f != 0x55 {
		return 0, 0, false
	}
	return binary.BigEndian.Uint16(p[4:]), binary.BigEndian.Uint16(p[6:]), true
}

// resendPacket wraps a stored audio packet for the control channel.
func resendPacket(pkt []byte) []byte {
	return append([]byte{0x80, 0xd6, 0x00, 0x00}, pkt...)
}

// framesDuration is the play time of n frames, exact for any n.
func framesDuration(n int64) time.Duration {
	return time.Duration(n/AudioSampleRate)*time.Second + time.Duration(n%AudioSampleRate)*time.Second/AudioSampleRate
}

// durationFrames is the frame count of d, rounded to the nearest frame, so
// it inverts framesDuration.
func durationFrames(d time.Duration) int64 {
	d = max(d, 0)
	return int64(d/time.Second)*AudioSampleRate + (int64(d%time.Second)*AudioSampleRate+int64(time.Second)/2)/int64(time.Second)
}

// playedFrames is how much of a run that began sending elapsed ago and has
// sent frames has played: each frame plays delay frames after it was due.
func playedFrames(elapsed time.Duration, sent, delay int64) int64 {
	return min(max(durationFrames(elapsed)-delay, 0), sent)
}
