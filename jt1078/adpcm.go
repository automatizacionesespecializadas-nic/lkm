package jt1078

// adpcm.go: decodificador IMA-ADPCM (PT=26, "ADPCMA" de JT/T 1078) y
// codificador G.711 A-law. No depende de nada del resto de LKM: solo
// stdlib. Convierte el audio de la camara a G.711A, que LKM ya sabe
// empaquetar/transcodificar.

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

var imaIndexTable = [16]int{-1, -1, -1, -1, 2, 4, 6, 8, -1, -1, -1, -1, 2, 4, 6, 8}

var imaStepTable = [89]int{
	7, 8, 9, 10, 11, 12, 13, 14, 16, 17,
	19, 21, 23, 25, 28, 31, 34, 37, 41, 45,
	50, 55, 60, 66, 73, 80, 88, 97, 107, 118,
	130, 143, 157, 173, 190, 209, 230, 253, 279, 307,
	337, 371, 408, 449, 494, 544, 598, 658, 724, 796,
	876, 963, 1060, 1166, 1282, 1411, 1552, 1707, 1878, 2066,
	2272, 2499, 2749, 3024, 3327, 3660, 4026, 4428, 4871, 5358,
	5894, 6484, 7132, 7845, 8630, 9493, 10442, 11487, 12635, 13899,
	15289, 16818, 18500, 20350, 22385, 24623, 27086, 29794, 32767,
}

// ADPCMALayout describe como viene empaquetado el audio de la camara.
// Hay que confirmarlo con bytes reales (ver adpcm_probe_test.go).
type ADPCMALayout struct {
	// BlockHeader: true si cada trama empieza con 4 bytes de estado IMA
	// (predictor int16 little-endian, indice uint8, reservado) despues
	// del encabezado HiSilicon. false: solo nibbles, con el estado
	// arrastrado entre tramas.
	BlockHeader bool
	// HighNibbleFirst: true si el nibble alto se decodifica primero.
	HighNibbleFirst bool
	// NoHeaderSample: no emitir el predictor de la cabecera como muestra.
	NoHeaderSample bool
	// SkipState: omitir los 4 bytes de estado y conservar el estado entre tramas.
	SkipState bool
}

// DefaultADPCMALayout es el formato IMA/WAV estandar. SUPOSICION: no esta
// verificada contra la Streamax; confirmar con adpcm_probe_test.go.
var DefaultADPCMALayout = ADPCMALayout{BlockHeader: true, HighNibbleFirst: false}

// ADPCMADecoder conserva el estado entre tramas (solo se usa sin BlockHeader).
type ADPCMADecoder struct {
	Layout ADPCMALayout
	pred   int
	index  int
}

func NewADPCMADecoder(l ADPCMALayout) *ADPCMADecoder { return &ADPCMADecoder{Layout: l} }

// StripHiSiliconHeader quita el encabezado de 4 bytes 00 01 xx 00 si esta.
func StripHiSiliconHeader(b []byte) ([]byte, bool) {
	if len(b) >= 4 && b[0] == 0x00 && b[1] == 0x01 && b[3] == 0x00 {
		return b[4:], true
	}
	return b, false
}

func (d *ADPCMADecoder) nibble(n byte) int16 {
	step := imaStepTable[d.index]
	diff := step >> 3
	if n&4 != 0 {
		diff += step
	}
	if n&2 != 0 {
		diff += step >> 1
	}
	if n&1 != 0 {
		diff += step >> 2
	}
	if n&8 != 0 {
		d.pred -= diff
	} else {
		d.pred += diff
	}
	if d.pred > 32767 {
		d.pred = 32767
	} else if d.pred < -32768 {
		d.pred = -32768
	}
	d.index += imaIndexTable[n&0x0f]
	if d.index < 0 {
		d.index = 0
	} else if d.index > 88 {
		d.index = 88
	}
	return int16(d.pred)
}

var ErrADPCMShort = errors.New("adpcm: trama demasiado corta")

// Decode convierte UNA trama de audio JT1078 (payload tras la cabecera RTP
// de JT1078) a PCM16 mono. Si la trama no se puede interpretar devuelve error
// y el llamador debe DESCARTAR ese audio (el video no se toca).
func (d *ADPCMADecoder) Decode(frame []byte) ([]int16, error) {
	data, _ := StripHiSiliconHeader(frame)
	if d.Layout.SkipState {
		if len(data) < 5 {
			return nil, ErrADPCMShort
		}
		// El estado IMA se conserva entre tramas; solo se omite la cabecera.
		return d.nibbles(make([]int16, 0, (len(data)-4)*2), data[4:]), nil
	}
	if d.Layout.BlockHeader {
		if len(data) < 5 {
			return nil, ErrADPCMShort
		}
		d.pred = int(int16(uint16(data[0]) | uint16(data[1])<<8))
		d.index = int(data[2])
		if d.index > 88 {
			return nil, errors.New("adpcm: indice de estado invalido")
		}
		out := make([]int16, 0, (len(data)-4)*2+1)
		if !d.Layout.NoHeaderSample {
			out = append(out, int16(d.pred))
		}
		data = data[4:]
		out = d.nibbles(out, data)
		return out, nil
	}
	if len(data) == 0 {
		return nil, ErrADPCMShort
	}
	return d.nibbles(make([]int16, 0, len(data)*2), data), nil
}

func (d *ADPCMADecoder) nibbles(out []int16, data []byte) []int16 {
	for _, b := range data {
		lo, hi := b&0x0f, b>>4
		if d.Layout.HighNibbleFirst {
			out = append(out, d.nibble(hi), d.nibble(lo))
		} else {
			out = append(out, d.nibble(lo), d.nibble(hi))
		}
	}
	return out
}

// LinearToALaw codifica una muestra PCM16 a G.711 A-law (ITU-T G.711,
// algoritmo de referencia de Sun).
func LinearToALaw(pcm int16) byte {
	segEnd := [8]int{0x1F, 0x3F, 0x7F, 0xFF, 0x1FF, 0x3FF, 0x7FF, 0xFFF}
	v := int(pcm) >> 3
	var mask int
	if v >= 0 {
		mask = 0xD5
	} else {
		mask = 0x55
		v = -v - 1
	}
	seg := 8
	for i, e := range segEnd {
		if v <= e {
			seg = i
			break
		}
	}
	if seg >= 8 {
		return byte(0x7F ^ mask)
	}
	aval := seg << 4
	if seg < 2 {
		aval |= (v >> 1) & 0x0F
	} else {
		aval |= (v >> uint(seg)) & 0x0F
	}
	return byte(aval ^ mask)
}

// PCMToALaw convierte un bloque de PCM16 a bytes G.711A.
func PCMToALaw(pcm []int16) []byte {
	out := make([]byte, len(pcm))
	for i, s := range pcm {
		out[i] = LinearToALaw(s)
	}
	return out
}

// ADPCMAFrameToG711A: atajo para el demuxer. Devuelve nil si no se pudo
// decodificar (el llamador descarta el audio de esa trama). Nunca entra en
// panico: cualquier fallo se traduce en "sin audio" para esa trama.
func (d *ADPCMADecoder) ADPCMAFrameToG711A(frame []byte) (out []byte) {
	defer func() {
		if r := recover(); r != nil {
			out = nil
		}
	}()
	pcm, err := d.Decode(frame)
	if err != nil || len(pcm) == 0 {
		return nil
	}
	return PCMToALaw(pcm)
}

// ADPCMALayoutFromEnv lee LKM_ADPCM_LAYOUT = A-H (por defecto A):
//
//	A: cabecera de estado IMA, nibble bajo primero, predictor como muestra
//	B: cabecera de estado IMA, nibble alto primero, predictor como muestra
//	C: sin cabecera IMA, nibble bajo primero, estado continuo
//	D: sin cabecera IMA, nibble alto primero, estado continuo
//	E: omite los 4 bytes de estado; estado continuo, nibble bajo primero
//	F: cabecera IMA, nibble bajo primero, sin muestra extra del predictor
//	G: como E, nibble alto primero
//	H: como F, nibble alto primero
//
// Permite cambiar de layout desde Railway sin recompilar.
func ADPCMALayoutFromEnv() ADPCMALayout {
	switch strings.ToUpper(strings.TrimSpace(os.Getenv("LKM_ADPCM_LAYOUT"))) {
	case "B":
		return ADPCMALayout{BlockHeader: true, HighNibbleFirst: true}
	case "C":
		return ADPCMALayout{BlockHeader: false, HighNibbleFirst: false}
	case "D":
		return ADPCMALayout{BlockHeader: false, HighNibbleFirst: true}
	case "E":
		return ADPCMALayout{SkipState: true}
	case "F":
		return ADPCMALayout{BlockHeader: true, NoHeaderSample: true}
	case "G":
		return ADPCMALayout{SkipState: true, HighNibbleFirst: true}
	case "H":
		return ADPCMALayout{BlockHeader: true, NoHeaderSample: true, HighNibbleFirst: true}
	default:
		return DefaultADPCMALayout
	}
}

var (
	dumpOnce sync.Once
	dumpLeft int64
)

// DumpADPCMAFrame imprime en hexadecimal las primeras N tramas de audio
// PT=26 (N = LKM_ADPCM_DUMP, por defecto 0 = no imprime nada). Sirve para
// capturar bytes reales y confirmar el formato.
func DumpADPCMAFrame(frame []byte) {
	dumpOnce.Do(func() {
		n, _ := strconv.ParseInt(strings.TrimSpace(os.Getenv("LKM_ADPCM_DUMP")), 10, 64)
		atomic.StoreInt64(&dumpLeft, n)
	})
	if atomic.LoadInt64(&dumpLeft) <= 0 {
		return
	}
	if atomic.AddInt64(&dumpLeft, -1) < 0 {
		return
	}
	fmt.Printf("ADPCMA-DUMP %d %s\n", len(frame), hex.EncodeToString(frame))
}
