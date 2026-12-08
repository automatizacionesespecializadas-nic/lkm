package jt1078

// Herramienta de diagnostico (no corre en el CI normal).
//
//   ADPCM_PROBE_FILE=audio.txt go test ./jt1078 -run TestProbe -v
//
// audio.txt: un payload de audio PT=26 por linea, en hexadecimal
// (los bytes DESPUES de la cabecera RTP de JT1078, empezando por 00 01 xx 00).
// Escribe 4 WAV (probe_A..D.wav, 8 kHz mono).
// Escucha los WAV: el que suene a voz o ruido ambiente reconocible es el
// layout correcto. NO hay metrica automatica: una "aspereza" probada con
// datos sinteticos no distinguio el layout bueno del malo.

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"
)

func writeWAV(path string, pcm []int16, rate int) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	dataLen := uint32(len(pcm) * 2)
	hdr := []interface{}{
		[]byte("RIFF"), 36 + dataLen, []byte("WAVE"), []byte("fmt "), uint32(16),
		uint16(1), uint16(1), uint32(rate), uint32(rate * 2), uint16(2), uint16(16),
		[]byte("data"), dataLen,
	}
	for _, h := range hdr {
		if err := binary.Write(f, binary.LittleEndian, h); err != nil {
			return err
		}
	}
	return binary.Write(f, binary.LittleEndian, pcm)
}

func TestProbe(t *testing.T) {
	path := os.Getenv("ADPCM_PROBE_FILE")
	if path == "" {
		t.Skip("define ADPCM_PROBE_FILE para usar la herramienta")
	}
	fh, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	var frames [][]byte
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := strings.Join(strings.Fields(sc.Text()), "")
		if line == "" {
			continue
		}
		b, err := hex.DecodeString(line)
		if err != nil {
			t.Fatalf("linea no hexadecimal: %v", err)
		}
		frames = append(frames, b)
	}
	layouts := map[string]ADPCMALayout{
		"A": {BlockHeader: true, HighNibbleFirst: false},
		"B": {BlockHeader: true, HighNibbleFirst: true},
		"C": {BlockHeader: false, HighNibbleFirst: false},
		"D": {BlockHeader: false, HighNibbleFirst: true},
	}
	for _, name := range []string{"A", "B", "C", "D"} {
		d := NewADPCMADecoder(layouts[name])
		var all []int16
		for _, f := range frames {
			if p, err := d.Decode(f); err == nil {
				all = append(all, p...)
			}
		}
		out := fmt.Sprintf("probe_%s.wav", name)
		if err := writeWAV(out, all, 8000); err != nil {
			t.Fatal(err)
		}
		t.Logf("layout %s -> %s  muestras=%d", name, out, len(all))
	}
}
