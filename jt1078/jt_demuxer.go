package jt1078

import (
	"fmt"

	"github.com/lkmio/avformat"
	"github.com/lkmio/avformat/utils"
)

type Demuxer struct {
	avformat.BaseDemuxer
	prevPacket       *Packet
	sim              string
	channel          int
	lastError        string
	version          int
	adpcmDecoder     *ADPCMADecoder
	audioProbeLogged bool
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
			fmt.Printf("JT1078 AUDIO PROBE source=%s/%d pt=%d codec=ADPCMA->PCMA payload=%d ts=%d layout_block_header=%t layout_high_nibble_first=%t\n", d.sim, d.channel, d.prevPacket.pt, len(bytes), d.prevPacket.ts, layout.BlockHeader, layout.HighNibbleFirst)
		} else if probeErr, probeCodec := PT2CodecID(d.prevPacket.pt); probeErr == nil {
			fmt.Printf("JT1078 AUDIO PROBE source=%s/%d pt=%d codec=%s payload=%d ts=%d\n", d.sim, d.channel, d.prevPacket.pt, probeCodec.String(), len(bytes), d.prevPacket.ts)
		} else {
			fmt.Printf("JT1078 AUDIO PROBE source=%s/%d pt=%d codec=UNKNOWN payload=%d ts=%d error=%v\n", d.sim, d.channel, d.prevPacket.pt, len(bytes), d.prevPacket.ts, probeErr)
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
			// JT/T 1078 ya identifica el tipo de frame en la cabecera:
			// 0=I, 1=P, 2=B. Esa marca del protocolo es la fuente primaria
			// para segmentación HLS; el parser del payload queda como respaldo.
			// Si el parser H264/H265 no reconoce el IDR, HLS espera el siguiente
			// keyframe y puede acumular decenas de segundos antes de publicar.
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
		// 过滤空数据
		return 0, nil
	}

	// 如果时间戳或者负载类型发生变化, 认为是新的音视频帧，处理前一包，创建AVPacket，回调给PublishSource。
	// 分包标记可能不靠谱
	if d.prevPacket != nil && (d.prevPacket.ts != packet.ts || d.prevPacket.pt != packet.pt) {
		err := d.ProcessPrevPacket()
		if err != nil && err.Error() != d.lastError {
			println(err.Error())
			d.lastError = err.Error()
		}
	}

	if d.prevPacket == nil {
		d.prevPacket = &Packet{}
		d.sim = packet.simNumber
		d.channel = int(packet.channelNumber)
	}

	var mediaType utils.AVMediaType
	if packet.packetType < AudioFrameMark {
		mediaType = utils.AVMediaTypeVideo
	} else if packet.packetType == AudioFrameMark {
		mediaType = utils.AVMediaTypeAudio
	} else {
		// 透传数据, 丢弃
		return len(data), nil
	}

	index := d.FindBufferIndex(int(packet.pt))
	_, err := d.DataPipeline.Write(packet.payload, index, mediaType)
	if err != nil {
		panic(err)
	}

	*d.prevPacket = packet
	return len(data), nil
}

func NewDemuxer(version int) *Demuxer {
	return &Demuxer{
		BaseDemuxer: avformat.BaseDemuxer{
			DataPipeline: &avformat.StreamsBuffer{},
			Name:         "jt1078", // vob
			AutoFree:     false,
		},
		version: version,
	}
}
