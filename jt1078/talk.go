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
	session     *Session
	seq         uint32
	enc         imaEnc
	startedAt   time.Time
	sentPackets uint64
	pcmMu       sync.Mutex
	pcmBuffer   []int16
	pcmaBuffer  []byte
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
	// Un frame de 320 muestras (40 ms a 8 kHz) ocupa 4 bytes
	// de estado IMA + 160 bytes de nibbles. La última media muestra
	// queda rellenada con cero cuando el número de nibbles es impar.
	const frameSamples = 320
	if len(pcm) != frameSamples {
		return nil
	}
	bodyLen := 4 + (frameSamples / 2)
	// Cabecera Hisilicon: 0x00, 0x01, longitud del cuerpo en palabras de 16 bits, 0x00.
	wordLen := byte(bodyLen / 2)
	out := make([]byte, 4, 4+bodyLen)
	out[0] = 0x00
	out[1] = 0x01
	out[2] = wordLen
	out[3] = 0x00

	out = append(out, byte(uint16(pcm[0])), byte(uint16(pcm[0])>>8), byte(t.enc.index), 0x00)
	for i := 1; i < len(pcm); i += 2 {
		lo := t.enc.nibble(int(pcm[i]))
		var hi byte
		if i+1 < len(pcm) {
			hi = t.enc.nibble(int(pcm[i+1]))
		}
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

	codec := strings.ToLower(targetCodec)
	type audioFrame struct {
		pt      byte
		payload []byte
	}
	var frames []audioFrame

	switch codec {
	case "adpcma", "26":
		pt := byte(PTAudioADPCMA)
		var pcm []int16
		if strings.ToLower(inputFormat) == "pcma" {
			pcm = make([]int16, len(raw))
			for i, a := range raw {
				pcm[i] = int16(aLawToLinear(a))
			}
		} else {
			pcm = bytesToPCM16LE(raw)
		}
		// El navegador entrega bloques PCM de tamaño variable. El ADPCM-A
		// Hisilicon observado en el flujo del DVR usa tramas de 320 muestras.
		// Acumulamos sobrantes entre mensajes y nunca enviamos tramas parciales.
		t.pcmMu.Lock()
		t.pcmBuffer = append(t.pcmBuffer, pcm...)
		for len(t.pcmBuffer) >= 320 {
			samples := append([]int16(nil), t.pcmBuffer[:320]...)
			t.pcmBuffer = t.pcmBuffer[320:]
			payload := t.pcmToADPCMAHisilicon(samples)
			if len(payload) != 168 || payload[0] != 0x00 || payload[1] != 0x01 || payload[2] != 0x52 || payload[3] != 0x00 {
				t.pcmMu.Unlock()
				return fmt.Errorf("trama ADPCM-A Hisilicon invalida: bytes=%d header=%x", len(payload), payload[:minInt(len(payload), 4)])
			}
			frames = append(frames, audioFrame{pt: pt, payload: payload})
		}
		pendingSamples := len(t.pcmBuffer)
		t.pcmMu.Unlock()
		if len(frames) == 0 {
			lkmLog.Sugar.Debugf("JT1078 talkback PCM en buffer source=%s input_bytes=%d pending_samples=%d codec=adpcma", sessionID, len(raw), pendingSamples)
			return nil
		}
	default:
		pt := byte(PTAudioG711A)
		const frameSamples = 320 // JT1078 audio frame: 40 ms at 8 kHz.
		if strings.ToLower(inputFormat) == "pcma" {
			// Keep incoming G.711A input aligned to complete 40 ms frames.
			t.pcmMu.Lock()
			t.pcmaBuffer = append(t.pcmaBuffer, raw...)
			for len(t.pcmaBuffer) >= frameSamples {
				payload := append([]byte(nil), t.pcmaBuffer[:frameSamples]...)
				t.pcmaBuffer = t.pcmaBuffer[frameSamples:]
				frames = append(frames, audioFrame{pt: pt, payload: payload})
			}
			pending := len(t.pcmaBuffer)
			t.pcmMu.Unlock()
			if len(frames) == 0 {
				lkmLog.Sugar.Debugf("JT1078 talkback G711A en buffer source=%s input_bytes=%d pending_samples=%d", sessionID, len(raw), pending)
				return nil
			}
		} else {
			// Browser AudioWorklet packet sizes vary with the hardware sample
			// rate (e.g. 372 samples at 44.1 kHz input). Reassemble PCM and emit
			// fixed 320-sample frames so the DVR always receives 40 ms packets.
			pcm := bytesToPCM16LE(raw)
			t.pcmMu.Lock()
			t.pcmBuffer = append(t.pcmBuffer, pcm...)
			for len(t.pcmBuffer) >= frameSamples {
				samples := append([]int16(nil), t.pcmBuffer[:frameSamples]...)
				t.pcmBuffer = t.pcmBuffer[frameSamples:]
				payload := PCMToALaw(samples)
				if len(payload) > 0 {
					frames = append(frames, audioFrame{pt: pt, payload: payload})
				}
			}
			pending := len(t.pcmBuffer)
			t.pcmMu.Unlock()
			if len(frames) == 0 {
				lkmLog.Sugar.Debugf("JT1078 talkback PCM en buffer source=%s input_bytes=%d pending_samples=%d codec=g711a", sessionID, len(raw), pending)
				return nil
			}
		}
	}

	is2019 := demuxer.version == 2019
	simLen, hdrLen := 6, 26
	if is2019 {
		simLen, hdrLen = 10, 30
	}

	for _, frame := range frames {
		pkt := make([]byte, hdrLen+len(frame.payload))
		copy(pkt[:4], []byte{0x30, 0x31, 0x63, 0x64})
		pkt[4] = 0x81
		pkt[5] = 0x80 | (frame.pt & 0x7F)
		seq := uint16(atomic.AddUint32(&t.seq, 1) - 1)
		binary.BigEndian.PutUint16(pkt[6:8], seq)
		copy(pkt[8:8+simLen], simToBCD(demuxer.sim, simLen))
		offset := 8 + simLen
		pkt[offset] = byte(demuxer.channel)
		offset++
		pkt[offset] = AudioFrameMark << 4
		offset++
		ts := uint64(time.Since(t.startedAt).Milliseconds())
		binary.BigEndian.PutUint64(pkt[offset:offset+8], ts)
		offset += 8
		binary.BigEndian.PutUint16(pkt[offset:offset+2], uint16(len(frame.payload)))
		offset += 2
		copy(pkt[offset:], frame.payload)

		session.writeMu.Lock()
		written, err := session.Conn.Write(pkt)
		session.writeMu.Unlock()
		if err != nil {
			lkmLog.Sugar.Errorf("JT1078 talkback TCP write failed source=%s remote=%v payload_bytes=%d packet_bytes=%d err=%v", session.GetID(), session.Conn.RemoteAddr(), len(frame.payload), len(pkt), err)
			return fmt.Errorf("JT1078 write failed: %w", err)
		}
		if written != len(pkt) {
			return fmt.Errorf("JT1078 short write: %d of %d bytes", written, len(pkt))
		}
		count := atomic.AddUint64(&t.sentPackets, 1)
		if count == 1 || count%50 == 0 {
			lkmLog.Sugar.Infof("JT1078 talkback packet sent source=%s packet=%d remote=%s codec=%s pt=%d seq=%d payload_bytes=%d packet_bytes=%d timestamp_ms=%d pcm_frame_samples=%d",
				session.GetID(), count, session.Conn.RemoteAddr(), codec, frame.pt, seq, len(frame.payload), written, ts, 320)
		}
	}
	return nil
}

func minInt(a, b int) int {
	if a < b { return a }
	return b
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
