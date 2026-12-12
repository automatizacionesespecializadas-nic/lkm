package jt1078

import (
	"fmt"
	"time"

	"github.com/lkmio/avformat"
	"github.com/lkmio/avformat/utils"
)

type Demuxer struct {
	avformat.BaseDemuxer
	prevPacket       *Packet
	hasPrevPacket    bool
	sim              string
	channel          int
	lastError        string
	version          int
	adpcmDecoder     *ADPCMADecoder
	audioProbeLogged bool

	// Diagnostico pasivo JT1078: no modifica paquetes ni temporizacion del stream.
	diagWindowStart time.Time
	diagLastArrival time.Time
	diagHasSeq      bool
	diagLastSeq     uint16
	diagPackets     uint64
	diagVideoPackets uint64
	diagVideoBytes  uint64
	diagAudioPackets uint64
	diagAudioBytes  uint64
	diagSeqMissing  uint64
	diagSeqDuplicate uint64
	diagSeqBackward uint64
	diagArrivalStalls uint64
	diagMaxArrivalGap time.Duration
	diagVideoHasTS bool
	diagVideoLastTS uint64
	diagVideoTSGaps uint64
	diagVideoTSBackward uint64
	diagVideoMaxTSGap uint64
}

func (d *Demuxer) recordDiagnostics(packet *Packet) {
	now := time.Now()
	if d.diagWindowStart.IsZero() {
		d.diagWindowStart = now
	}
	if !d.diagLastArrival.IsZero() {
		gap := now.Sub(d.diagLastArrival)
		if gap > d.diagMaxArrivalGap {
			d.diagMaxArrivalGap = gap
		}
		if gap >= 250*time.Millisecond {
			d.diagArrivalStalls++
		}
	}
	d.diagLastArrival = now

	if d.diagHasSeq {
		delta := uint16(packet.seq - d.diagLastSeq) // aritmetica modular uint16
		switch {
		case delta == 0:
			d.diagSeqDuplicate++
		case delta > 1 && delta < 0x8000:
			d.diagSeqMissing += uint64(delta - 1)
		case delta >= 0x8000:
			d.diagSeqBackward++
		}
	}
	d.diagLastSeq = packet.seq
	d.diagHasSeq = true
	d.diagPackets++

	if packet.packetType < AudioFrameMark {
		d.diagVideoPackets++
		d.diagVideoBytes += uint64(len(packet.payload))
		if packet.ts != 0 {
			if d.diagVideoHasTS && packet.ts != d.diagVideoLastTS {
				if packet.ts > d.diagVideoLastTS {
					delta := packet.ts - d.diagVideoLastTS
					if delta > d.diagVideoMaxTSGap {
						d.diagVideoMaxTSGap = delta
					}
					if delta >= 1000 {
						d.diagVideoTSGaps++
					}
				} else {
					d.diagVideoTSBackward++
				}
			}
			d.diagVideoLastTS = packet.ts
			d.diagVideoHasTS = true
		}
	} else if packet.packetType == AudioFrameMark {
		d.diagAudioPackets++
		d.diagAudioBytes += uint64(len(packet.payload))
	}

	if now.Sub(d.diagWindowStart) >= 5*time.Second {
		elapsed := now.Sub(d.diagWindowStart).Seconds()
		fmt.Printf("JT1078 VIDEO DIAG source=%s/%d window=%.1fs packets=%d video_packets=%d video_kbps=%.1f audio_packets=%d audio_kbps=%.1f seq_missing=%d seq_duplicate=%d seq_backward=%d arrival_stalls_ge250ms=%d arrival_max_gap_ms=%d video_ts_gaps_ge1000ms=%d video_ts_backward=%d video_ts_max_delta_ms=%d last_seq=%d last_video_ts=%d\\n",
			d.sim, d.channel, elapsed, d.diagPackets, d.diagVideoPackets,
			float64(d.diagVideoBytes)*8/elapsed/1000, d.diagAudioPackets,
			float64(d.diagAudioBytes)*8/elapsed/1000, d.diagSeqMissing,
			d.diagSeqDuplicate, d.diagSeqBackward, d.diagArrivalStalls,
			d.diagMaxArrivalGap.Milliseconds(), d.diagVideoTSGaps,
			d.diagVideoTSBackward, d.diagVideoMaxTSGap, d.diagLastSeq,
			d.diagVideoLastTS)
		d.diagWindowStart = now
		d.diagPackets = 0
		d.diagVideoPackets = 0
		d.diagVideoBytes = 0
		d.diagAudioPackets = 0
		d.diagAudioBytes = 0
		d.diagSeqMissing = 0
		d.diagSeqDuplicate = 0
		d.diagSeqBackward = 0
		d.diagArrivalStalls = 0
		d.diagMaxArrivalGap = 0
		d.diagVideoTSGaps = 0
		d.diagVideoTSBackward = 0
		d.diagVideoMaxTSGap = 0
	}
}

func (d *Demuxer) ProcessPrevPacket() error {
	var codec utils.AVCodecID
	index := d.FindBufferIndex(int(d.prevPacket.pt))
	bytes, err := d.BaseDemuxer.DataPipeline.Fetch(index)
	if err != nil {
		return err
	}

	if d.prevPacket.packetType == AudioFrameMark && !d.audioProbeLogged {
		if d.prevPacket.pt == PTAudioADPCMA {
			layout := ADPCMALayoutFromEnv()
			fmt.Printf("JT1078 AUDIO PROBE source=%s/%d pt=%d codec=ADPCMA->PCMA payload=%d ts=%d layout_block_header=%t layout_high_nibble_first=%t\\n", d.sim, d.channel, d.prevPacket.pt, len(bytes), d.prevPacket.ts, layout.BlockHeader, layout.HighNibbleFirst)
		} else if probeErr, probeCodec := PT2CodecID(d.prevPacket.pt); probeErr == nil {
			fmt.Printf("JT1078 AUDIO PROBE source=%s/%d pt=%d codec=%s payload=%d ts=%d\\n", d.sim, d.channel, d.prevPacket.pt, probeCodec.String(), len(bytes), d.prevPacket.ts)
		} else {
			fmt.Printf("JT1078 AUDIO PROBE source=%s/%d pt=%d codec=UNKNOWN payload=%d ts=%d error=%v\\n", d.sim, d.channel, d.prevPacket.pt, len(bytes), d.prevPacket.ts, probeErr)
		}
		d.audioProbeLogged = true
	}

	if d.prevPacket.packetType == AudioFrameMark && d.prevPacket.pt == PTAudioADPCMA {
		DumpADPCMAFrame(bytes) // CAMBIO 1: volcado de diagnostico (LKM_ADPCM_DUMP)
		if d.adpcmDecoder == nil {
			d.adpcmDecoder = NewADPCMADecoder(ADPCMALayoutFromEnv()) // CAMBIO 2: layout por variable (LKM_ADPCM_LAYOUT)
		}
		g711Bytes := d.adpcmDecoder.ADPCMAFrameToG711A(bytes)
		if len(g711Bytes) == 0 {
			d.BaseDemuxer.DataPipeline.DiscardBackPacket(index)
			return nil
		}
		d.OnAudioPacket(index, utils.AVCodecIdPCMALAW, g711Bytes, int64(d.prevPacket.ts))
	} else {
		if err, codec = PT2CodecID(d.prevPacket.pt); err != nil {
			d.BaseDemuxer.DataPipeline.DiscardBackPacket(index)
			return err
		}

		if d.prevPacket.packetType == AudioFrameMark {
			d.OnAudioPacket(index, codec, bytes, int64(d.prevPacket.ts))
		} else if d.prevPacket.packetType < AudioFrameMark {
			isKeyFrame := d.prevPacket.packetType == VideoIFrameMark ||
				avformat.IsKeyFrame(codec, bytes)
			d.OnVideoPacket(index, codec, bytes, isKeyFrame, int64(d.prevPacket.ts), int64(d.prevPacket.ts), avformat.PacketTypeAnnexB)
		}
	}

	if !d.Completed && d.Tracks.Size() > 1 {
		d.TryCompleteProbe()
	}
	return nil
}

func (d *Demuxer) Input(data []byte) (int, error) {
	packet := Packet{
		version: d.version,
	}
	if err := packet.Unmarshal(data); err != nil {
		return 0, err
	} else if len(packet.payload) == 0 {
		return 0, nil
	}

	if d.prevPacket == nil {
		d.prevPacket = &Packet{}
		d.sim = packet.simNumber
		d.channel = int(packet.channelNumber)
	}
	d.recordDiagnostics(&packet)

	if d.hasPrevPacket && d.prevPacket != nil && (d.prevPacket.ts != packet.ts || d.prevPacket.pt != packet.pt) {
		err := d.ProcessPrevPacket()
		if err != nil && err.Error() != d.lastError {
			println(err.Error())
			d.lastError = err.Error()
		}
	}

	var mediaType utils.AVMediaType
	if packet.packetType < AudioFrameMark {
		mediaType = utils.AVMediaTypeVideo
	} else if packet.packetType == AudioFrameMark {
		mediaType = utils.AVMediaTypeAudio
	} else {
		return len(data), nil
	}

	index := d.FindBufferIndex(int(packet.pt))
	_, err := d.DataPipeline.Write(packet.payload, index, mediaType)
	if err != nil {
		panic(err)
	}

	*d.prevPacket = packet
	d.hasPrevPacket = true
	return len(data), nil
}

func NewDemuxer(version int) *Demuxer {
	return &Demuxer{
		BaseDemuxer: avformat.BaseDemuxer{
			DataPipeline: &avformat.StreamsBuffer{},
			Name:         "jt1078",
			AutoFree:     false,
		},
		version: version,
	}
}
