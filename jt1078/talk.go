package jt1078

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	lkmLog "github.com/lkmio/lkm/log"
)

var activeSessions sync.Map

func RegisterSession(id string, s *Session) {
	if id != "" && s != nil {
		activeSessions.Store(id, s)
	}
}

func UnregisterSession(id string) {
	if id != "" {
		activeSessions.Delete(id)
	}
}

func GetSession(id string) *Session {
	if v, ok := activeSessions.Load(id); ok {
		return v.(*Session)
	}
	return nil
}

// TalkSender empaqueta y envia audio de retorno (Servidor -> Camara) por el socket TCP de JT/T 1078.
type TalkSender struct {
	session   *Session
	seq       uint32
	enc       imaEnc
	startedAt   time.Time
	sentPackets uint64
}

func NewTalkSender(s *Session) *TalkSender {
	return &TalkSender{
		session:   s,
		startedAt: time.Now(),
	}
}

func simToBCD(sim string, length int) []byte {
	clean := strings.TrimSpace(sim)
	targetHexLen := length * 2
	if len(clean) < targetHexLen {
		clean = strings.Repeat("0", targetHexLen-len(clean)) + clean
	} else if len(clean) > targetHexLen {
		clean = clean[len(clean)-targetHexLen:]
	}
	b, err := hex.DecodeString(clean)
	if err != nil || len(b) != length {
		return make([]byte, length)
	}
	return b
}

// pcmToADPCMAHisilicon codifica PCM16 mono (8kHz) a IMA-ADPCM con cabecera Hisilicon de 4 bytes (00 01 len 00) + estado IMA de 4 bytes.
func (t *TalkSender) pcmToADPCMAHisilicon(pcm []int16) []byte {
	if len(pcm) == 0 {
		return nil
	}
	t.enc.pred = int(pcm[0])
	// Cuerpo: 4 bytes estado IMA (pred int16 LE, index uint8, 0x00) + nibbles empaquetados
	bodyLen := 4 + (len(pcm) / 2)
	// Cabecera Hisilicon: 0x00, 0x01, len_en_palabras_16bit, 0x00
	wordLen := byte(bodyLen / 2)
	out := make([]byte, 4, 4+bodyLen)
	out[0] = 0x00
	out[1] = 0x01
	out[2] = wordLen
	out[3] = 0x00

	out = append(out, byte(uint16(pcm[0])), byte(uint16(pcm[0])>>8), byte(t.enc.index), 0x00)
	for i := 1; i+1 < len(pcm); i += 2 {
		lo := t.enc.nibble(int(pcm[i]))
		hi := t.enc.nibble(int(pcm[i+1]))
		out = append(out, lo|(hi<<4))
	}
	return out
}

func bytesToPCM16LE(b []byte) []int16 {
	n := len(b) / 2
	pcm := make([]int16, n)
	for i := 0; i < n; i++ {
		pcm[i] = int16(binary.LittleEndian.Uint16(b[i*2:]))
	}
	return pcm
}

// SendAudio envia un bloque de audio al dispositivo conectado.
// inputFormat: "pcm" (PCM16 LE 8kHz mono) o "pcma" (G.711 A-law crudo).
// targetCodec: "pcma" (PT=6, recomendado por defecto) o "adpcma" (PT=26 con cabecera Hisilicon).
func (t *TalkSender) SendAudio(raw []byte, inputFormat string, targetCodec string) error {
	if t.session == nil {
		return fmt.Errorf("sesion jt1078 no disponible")
	}

	// El WebSocket de talkback puede abrirse antes de que el DVR termine
	// de crear la nueva conexión JT1078 solicitada por 0x9101. No debemos
	// quedar anclados a la sesión que existía al abrir el WebSocket:
	// resolver la sesión activa por SIM/canal en CADA bloque de audio.
	sessionID := t.session.GetID()
	session := GetSession(sessionID)
	if session == nil {
		return fmt.Errorf("no hay sesion JT1078 activa para talkback source=%s", sessionID)
	}
	if session.Conn == nil {
		return fmt.Errorf("conexion TCP JT1078 no disponible source=%s", sessionID)
	}

	demuxer, ok := session.TransDemuxer.(*Demuxer)
	if !ok || demuxer == nil {
		return fmt.Errorf("demuxer jt1078 invalido source=%s", sessionID)
	}

	var pt byte
	var payload []byte

	switch strings.ToLower(targetCodec) {
	case "adpcma", "26":
		pt = PTAudioADPCMA
		var pcm []int16
		if strings.ToLower(inputFormat) == "pcma" {
			pcm = make([]int16, len(raw))
			for i, a := range raw {
				pcm[i] = int16(aLawToLinear(a))
			}
		} else {
			pcm = bytesToPCM16LE(raw)
		}
		payload = t.pcmToADPCMAHisilicon(pcm)
	default:
		// Por defecto G.711 A-law (PT=6)
		pt = PTAudioG711A
		if strings.ToLower(inputFormat) == "pcma" {
			payload = raw
		} else {
			payload = PCMToALaw(bytesToPCM16LE(raw))
		}
	}

	// Un bloque vacío no es una transmisión exitosa: dejar evidencia explícita.
	if len(payload) == 0 {
		lkmLog.Sugar.Warnf("JT1078 talkback payload vacío source=%s input_bytes=%d input_format=%s target_codec=%s pcm_samples=%d",
			session.GetID(), len(raw), strings.ToLower(inputFormat), strings.ToLower(targetCodec), len(raw)/2)
		return nil
	}

	is2019 := demuxer.version == 2019
	simLen := 6
	hdrLen := 26
	if is2019 {
		simLen = 10
		hdrLen = 30
	}

	pkt := make([]byte, hdrLen+len(payload))
	// Cabecera magica JT/T 1078
	pkt[0] = 0x30
	pkt[1] = 0x31
	pkt[2] = 0x63
	pkt[3] = 0x64

	// Byte 4: V=2, P=0, X=0, CC=1 -> 0x81
	pkt[4] = 0x81
	// Byte 5: M=1 (bit 7) | PT (bits 0..6)
	pkt[5] = 0x80 | (pt & 0x7F)

	// JT/T 1078 inicia la secuencia RTP en 0 y aumenta por paquete.
	seq := uint16(atomic.AddUint32(&t.seq, 1) - 1)
	binary.BigEndian.PutUint16(pkt[6:8], seq)

	simBytes := simToBCD(demuxer.sim, simLen)
	copy(pkt[8:8+simLen], simBytes)

	offset := 8 + simLen
	// Canal logico
	pkt[offset] = byte(demuxer.channel)
	offset++
	// Tipo de dato (AudioFrameMark = 0b011 << 4 = 0x30) | Sub-paquete atomico (0x00)
	pkt[offset] = AudioFrameMark << 4
	offset++

	// Timestamp relativo en milisegundos desde el inicio del TalkSender.
	// JT/T 1078 define este campo como tiempo relativo de la trama, no epoch Unix.
	ts := uint64(time.Since(t.startedAt).Milliseconds())
	binary.BigEndian.PutUint64(pkt[offset:offset+8], ts)
	offset += 8

	// Longitud del payload (2 bytes)
	binary.BigEndian.PutUint16(pkt[offset:offset+2], uint16(len(payload)))
	offset += 2

	copy(pkt[offset:], payload)

session.writeMu.Lock()
defer session.writeMu.Unlock()

	// Registrar el socket real y el tamaño del paquete antes de escribir.
	count := atomic.LoadUint64(&t.sentPackets) + 1
	if count == 1 || count%50 == 0 {
		remote := "unknown"
		local := "unknown"
		if session.Conn.RemoteAddr() != nil { remote = session.Conn.RemoteAddr().String() }
		if session.Conn.LocalAddr() != nil { local = session.Conn.LocalAddr().String() }
		lkmLog.Sugar.Infof("JT1078 talkback write attempt source=%s remote=%s local=%s version=%d sim=%s channel=%d input_bytes=%d input_format=%s pcm_samples=%d codec=%s pt=%d payload_bytes=%d packet_bytes=%d seq=%d timestamp_ms=%d",
			session.GetID(), remote, local, demuxer.version, demuxer.sim, demuxer.channel, len(raw), strings.ToLower(inputFormat), len(raw)/2, strings.ToLower(targetCodec), pt, len(payload), len(pkt), seq, ts)
	}

	written, err := session.Conn.Write(pkt)
	if err != nil {
		lkmLog.Sugar.Errorf("JT1078 talkback TCP write failed source=%s packet=%d remote=%v payload_bytes=%d packet_bytes=%d err=%v", session.GetID(), count, session.Conn.RemoteAddr(), len(payload), len(pkt), err)
		return fmt.Errorf("JT1078 write failed: %w", err)
	}
	if written != len(pkt) {
		lkmLog.Sugar.Errorf("JT1078 talkback TCP short write source=%s packet=%d written=%d expected=%d remote=%v", session.GetID(), count, written, len(pkt), session.Conn.RemoteAddr())
		return fmt.Errorf("JT1078 short write: %d of %d bytes", written, len(pkt))
	}

	count = atomic.AddUint64(&t.sentPackets, 1)
	if count == 1 || count%50 == 0 {
		lkmLog.Sugar.Infof(
			"JT1078 talkback packet sent source=%s packet=%d remote=%s codec=%s pt=%d seq=%d payload_bytes=%d packet_bytes=%d timestamp_ms=%d",
			session.GetID(), count, session.Conn.RemoteAddr(), strings.ToLower(targetCodec), pt, seq, len(payload), written, ts,
		)
	}
	return nil
}

func aLawToLinear(a byte) int {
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
