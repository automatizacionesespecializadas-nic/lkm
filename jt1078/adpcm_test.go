package jt1078

import (
	"math"
	"testing"
)

// --- referencias solo para pruebas ---

func refALawToLinear(a byte) int {
	a ^= 0x55
	t := int(a&0x0f) << 4
	seg := int(a&0x70) >> 4
	switch seg {
	case 0:
		t += 8
	case 1:
		t += 0x108
	default:
		t += 0x108
		t <<= uint(seg - 1)
	}
	if a&0x80 != 0 {
		return t
	}
	return -t
}

// codificador IMA de referencia (algoritmo clasico de Intel/DVI).
type imaEnc struct{ pred, index int }

func (e *imaEnc) nibble(sample int) byte {
	step := imaStepTable[e.index]
	diff := sample - e.pred
	var n byte
	if diff < 0 {
		n = 8
		diff = -diff
	}
	vp := step >> 3
	if diff >= step {
		n |= 4
		diff -= step
		vp += step
	}
	if diff >= step>>1 {
		n |= 2
		diff -= step >> 1
		vp += step >> 1
	}
	if diff >= step>>2 {
		n |= 1
		vp += step >> 2
	}
	if n&8 != 0 {
		e.pred -= vp
	} else {
		e.pred += vp
	}
	if e.pred > 32767 {
		e.pred = 32767
	} else if e.pred < -32768 {
		e.pred = -32768
	}
	e.index += imaIndexTable[n]
	if e.index < 0 {
		e.index = 0
	} else if e.index > 88 {
		e.index = 88
	}
	return n
}

func sine(n int, amp, hz float64) []int16 {
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(amp * math.Sin(2*math.Pi*hz*float64(i)/8000))
	}
	return out
}

func snrDB(ref, got []int16) float64 {
	var sig, noise float64
	for i := range ref {
		r, g := float64(ref[i]), float64(got[i])
		sig += r * r
		noise += (r - g) * (r - g)
	}
	return 10 * math.Log10(sig/noise)
}

func TestALawRoundTrip(t *testing.T) {
	for v := -32768; v <= 32767; v += 7 {
		got := refALawToLinear(LinearToALaw(int16(v)))
		err := math.Abs(float64(got - v))
		// el error A-law es relativo; <= 4% del valor + 16 de piso
		if err > math.Abs(float64(v))*0.04+16 {
			t.Fatalf("A-law v=%d got=%d err=%.0f", v, got, err)
		}
	}
	// valores conocidos de la tabla G.711: silencio y extremos
	if LinearToALaw(0) != 0xD5 || LinearToALaw(-1) != 0x55 {
		t.Fatalf("silencio mal: %02x %02x", LinearToALaw(0), LinearToALaw(-1))
	}
}

func TestBlockHeaderLayout(t *testing.T) {
	pcm := sine(160, 8000, 440)
	e := &imaEnc{pred: int(pcm[0])}
	frame := []byte{0x00, 0x01, 0x52, 0x00, byte(uint16(pcm[0])), byte(uint16(pcm[0]) >> 8), 0, 0}
	recon := []int16{pcm[0]}
	for i := 1; i+1 < len(pcm); i += 2 {
		lo := e.nibble(int(pcm[i]))
		recon = append(recon, int16(e.pred))
		hi := e.nibble(int(pcm[i+1]))
		recon = append(recon, int16(e.pred))
		frame = append(frame, lo|hi<<4)
	}
	d := NewADPCMADecoder(ADPCMALayout{BlockHeader: true})
	got, err := d.Decode(frame)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(recon) {
		t.Fatalf("len %d != %d", len(got), len(recon))
	}
	// el decodificador debe reproducir EXACTAMENTE lo que reconstruye el codificador
	for i := range got {
		if got[i] != recon[i] {
			t.Fatalf("muestra %d: %d != %d", i, got[i], recon[i])
		}
	}
	// y la senal debe parecerse al original una vez adaptado el paso
	if s := snrDB(pcm[40:len(got)], got[40:]); s < 20 {
		t.Fatalf("SNR %.1f dB demasiado baja", s)
	}
	if g := d.ADPCMAFrameToG711A(frame); len(g) != len(got) {
		t.Fatalf("g711a len %d != %d", len(g), len(got))
	}
}

func TestRawLayoutKeepsState(t *testing.T) {
	pcm := sine(320, 8000, 300)
	e := &imaEnc{}
	var frames [][]byte
	for off := 0; off < len(pcm); off += 160 {
		f := []byte{0x00, 0x01, 0x50, 0x00}
		for i := off; i < off+160; i += 2 {
			lo := e.nibble(int(pcm[i]))
			hi := e.nibble(int(pcm[i+1]))
			f = append(f, lo|hi<<4)
		}
		frames = append(frames, f)
	}
	d := NewADPCMADecoder(ADPCMALayout{})
	var got []int16
	for _, f := range frames {
		p, err := d.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, p...)
	}
	if len(got) != len(pcm) {
		t.Fatalf("len %d != %d", len(got), len(pcm))
	}
	if s := snrDB(pcm[40:], got[40:]); s < 20 {
		t.Fatalf("SNR %.1f dB", s)
	}
}

func TestBadInputNeverPanics(t *testing.T) {
	d := NewADPCMADecoder(DefaultADPCMALayout)
	for _, f := range [][]byte{nil, {}, {0}, {0, 1, 2, 0}, {0, 1, 2, 0, 1}, make([]byte, 6)} {
		if g := d.ADPCMAFrameToG711A(f); g != nil && len(f) < 5 {
			t.Fatalf("debio descartar %v", f)
		}
	}
	bad := NewADPCMADecoder(DefaultADPCMALayout)
	if _, err := bad.Decode([]byte{0, 0, 200, 0, 1, 2}); err == nil {
		t.Fatal("indice > 88 debia dar error")
	}
}
