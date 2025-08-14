package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/bwmarrin/discordgo"
	"layeh.com/gopus"
)

// Simple WAV writer for 16-bit PCM little-endian
// Writes header on create and fixes sizes on close.
type wavWriter struct {
	file        *os.File
	dataBytes   uint32
	sampleRate  uint32
	channels    uint16
	bytesPerSam uint16
}

func newWavWriter(path string, sampleRate int, channels int) (*wavWriter, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	w := &wavWriter{
		file:        f,
		sampleRate:  uint32(sampleRate),
		channels:    uint16(channels),
		bytesPerSam: 2, // s16le
	}
	// RIFF header with placeholder sizes
	if _, err := f.Write([]byte("RIFF\x00\x00\x00\x00WAVE")); err != nil {
		f.Close()
		return nil, err
	}
	// fmt chunk
	if _, err := f.Write([]byte("fmt \x10\x00\x00\x00")); err != nil {
		f.Close()
		return nil, err
	}
	// AudioFormat(1=PCM) Channels SampleRate ByteRate BlockAlign BitsPerSample
	b := make([]byte, 16)
	binary.LittleEndian.PutUint16(b[0:], 1)
	binary.LittleEndian.PutUint16(b[2:], w.channels)
	binary.LittleEndian.PutUint32(b[4:], w.sampleRate)
	byteRate := w.sampleRate * uint32(w.channels) * uint32(w.bytesPerSam)
	binary.LittleEndian.PutUint32(b[8:], byteRate)
	blockAlign := w.channels * w.bytesPerSam
	binary.LittleEndian.PutUint16(b[12:], blockAlign)
	binary.LittleEndian.PutUint16(b[14:], 8* w.bytesPerSam)
	if _, err := f.Write(b); err != nil {
		f.Close()
		return nil, err
	}
	// data chunk header with placeholder size
	if _, err := f.Write([]byte("data\x00\x00\x00\x00")); err != nil {
		f.Close()
		return nil, err
	}
	return w, nil
}

func (w *wavWriter) WritePCM16(samples []int16) error {
	if w.file == nil {
		return errors.New("wavWriter closed")
	}
	buf := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(s))
	}
	n, err := w.file.Write(buf)
	w.dataBytes += uint32(n)
	return err
}

func (w *wavWriter) Close() error {
	if w.file == nil {
		return nil
	}
	// Fix sizes
	// RIFF chunk size at offset 4: 4 + (8 + Subchunk1Size) + (8 + Subchunk2Size)
	riffSize := 4 + (8 + 16) + (8 + w.dataBytes)
	if _, err := w.file.Seek(4, 0); err != nil {
		return err
	}
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, uint32(riffSize))
	if _, err := w.file.Write(b); err != nil {
		return err
	}
	// data chunk size at offset 40
	if _, err := w.file.Seek(40, 0); err != nil {
		return err
	}
	binary.LittleEndian.PutUint32(b, w.dataBytes)
	if _, err := w.file.Write(b); err != nil {
		return err
	}
	return w.file.Close()
}

// userStream holds per-SSRC decode/write state
type userStream struct {
	decoder  *gopus.Decoder
	writer   *wavWriter
	userID   string
	started  time.Time
}

func main() {
	token := os.Getenv("DISCORD_TOKEN")
	channelID := os.Getenv("VOICE_CHANNEL_ID")
	if token == "" || channelID == "" {
		log.Fatalf("Set DISCORD_TOKEN and VOICE_CHANNEL_ID in environment")
	}

	s, err := discordgo.New("Bot " + token)
	if err != nil {
		log.Fatalf("new session: %v", err)
	}
	// Intents required for voice
	s.Identify.Intents = discordgo.IntentsGuilds | discordgo.IntentsGuildVoiceStates

	if err := s.Open(); err != nil {
		log.Fatalf("open session: %v", err)
	}
	defer s.Close()
	log.Println("Gateway connected")

	ch, err := s.Channel(channelID)
	if err != nil {
		log.Fatalf("get channel: %v", err)
	}
	if ch.GuildID == "" {
		log.Fatalf("VOICE_CHANNEL_ID is not a guild voice channel")
	}

	vc, err := s.ChannelVoiceJoin(ch.GuildID, channelID, false, false)
	if err != nil {
		log.Fatalf("join voice: %v", err)
	}
	defer vc.Disconnect()
	log.Println("Joined voice channel")

	// Map SSRC<->User and per-user stream states
	var mu sync.RWMutex
	ssrcToUser := map[uint32]string{}
	streams := map[uint32]*userStream{}

	vc.AddHandler(func(_ *discordgo.VoiceConnection, vs *discordgo.VoiceSpeakingUpdate) {
		mu.Lock()
		defer mu.Unlock()
		if vs.Speaking {
			ssrcToUser[uint32(vs.SSRC)] = vs.UserID
			// Create stream on speaking start
			if _, ok := streams[uint32(vs.SSRC)]; !ok {
				userID := vs.UserID
				fileName := fmt.Sprintf("recordings/%s-%d.wav", userID, time.Now().UnixMilli())
				w, err := newWavWriter(fileName, 48000, 2)
				if err != nil {
					log.Printf("wav writer err for %s: %v", userID, err)
					return
				}
				dec, err := gopus.NewDecoder(48000, 2)
				if err != nil {
					log.Printf("decoder err: %v", err)
					w.Close()
					return
				}
				streams[uint32(vs.SSRC)] = &userStream{decoder: dec, writer: w, userID: userID, started: time.Now()}
				log.Printf("start speaking user=%s ssrc=%d -> %s", userID, vs.SSRC, fileName)
			}
		} else {
			// Speaking ended, close and delete stream
			if st, ok := streams[uint32(vs.SSRC)]; ok {
				_ = st.writer.Close()
				delete(streams, uint32(vs.SSRC))
				log.Printf("end speaking user=%s ssrc=%d", st.userID, vs.SSRC)
			}
		}
	})

	// Receive loop for Opus packets
	go func() {
		for pkt := range vc.OpusRecv {
			mu.RLock()
			st, ok := streams[pkt.SSRC]
			mu.RUnlock()
			if !ok {
				// No active stream for this SSRC yet
				continue
			}
			// Decode opus to PCM16
			// Provide maxSamples per channel (allow up to 40ms)
			pcm, err := st.decoder.Decode(pkt.Opus, 960*2, false)
			if err != nil {
				log.Printf("decode err (ssrc=%d): %v", pkt.SSRC, err)
				continue
			}
			if len(pcm) == 0 {
				continue
			}
			if err := st.writer.WritePCM16(pcm); err != nil {
				log.Printf("write wav err: %v", err)
			}
		}
		log.Println("OpusRecv channel closed")
	}()

	// Wait for interrupt
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	log.Println("Shutting down...")
}
