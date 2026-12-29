package wailsui

import (
	"encoding/binary"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

func spatialShift(samples []float32, delay int) []float32 {
	out := make([]float32, len(samples))
	for i := range samples {
		src := i - delay
		if src >= 0 && src < len(samples) {
			out[i] = samples[src]
		}
	}
	return out
}

func TestEstimateSpatialLagFindsChannelDelay(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	a := make([]float32, 16000)
	for i := range a {
		a[i] = float32(rng.NormFloat64())
	}
	for _, delay := range []int{-6, -2, 0, 3, 7} {
		b := spatialShift(a, delay)
		got, confidence := estimateSpatialLag(a, b, spatialMaxLag)
		if math.Abs(got-float64(delay)) > 0.6 {
			t.Fatalf("delay=%d 时估计 lag=%.2f，期望接近 %d", delay, got, delay)
		}
		if confidence < 0.5 {
			t.Fatalf("delay=%d 时相关置信度仅 %.2f", delay, confidence)
		}
	}
}

func TestSpatialFilterWithIdenticalChannelsReconstructsSpeech(t *testing.T) {
	in := testSpeechLike(16000, 16000, 0.06)
	out := spatialFilterSpeech(in, in)
	if len(out) != len(in) {
		t.Fatalf("输出长度 %d，期望 %d", len(out), len(in))
	}
	var dot, eIn, eOut float64
	for i := range in {
		dot += float64(in[i]) * float64(out[i])
		eIn += float64(in[i]) * float64(in[i])
		eOut += float64(out[i]) * float64(out[i])
	}
	if eIn == 0 || eOut == 0 || dot/math.Sqrt(eIn*eOut) < 0.98 {
		t.Fatalf("相同双声道应基本还原原音：energy %.4f -> %.4f, corr %.4f", eIn, eOut, dot/math.Sqrt(eIn*eOut))
	}
	if peak := testPeak(out); math.IsNaN(peak) || peak > 1 {
		t.Fatalf("非预期峰值 %v", peak)
	}
}

func TestSpatialFilterSuppressesOffDirectionSource(t *testing.T) {
	const rate = 16000
	target := testSpeechLike(rate, rate, 0.20)
	interferer := testSine(rate, 440, 0.02, rate)
	x0 := make([]float32, rate)
	for i := range x0 {
		x0[i] = target[i] + interferer[i]
	}
	x1 := make([]float32, rate)
	delayTarget := spatialShift(target, 4)
	delayInterferer := spatialShift(interferer, -5)
	for i := range x1 {
		x1[i] = delayTarget[i] + delayInterferer[i]
	}
	out := spatialFilterSpeech(x0, x1)
	var dotTarget, eTarget, dotInt, eInt, eOut float64
	for i := range out {
		dotTarget += float64(out[i]) * float64(target[i])
		dotInt += float64(out[i]) * float64(interferer[i])
		eTarget += float64(target[i]) * float64(target[i])
		eInt += float64(interferer[i]) * float64(interferer[i])
		eOut += float64(out[i]) * float64(out[i])
	}
	projTarget := dotTarget / math.Sqrt(eTarget)
	projInt := dotInt / math.Sqrt(eInt)
	if projTarget <= projInt*2 {
		t.Fatalf("目标方向/相干性掩模未明显偏向目标：targetProj=%.5f interferenceProj=%.5f outRMS=%.5f", projTarget, projInt, math.Sqrt(eOut/float64(len(out))))
	}
}

func TestPreprocessSpatialSpeechResamplesToMono16k(t *testing.T) {
	seconds := 1
	target := testSpeechLike(48000, 48000*seconds, 0.04)
	left := target
	right := spatialShift(target, 3)
	out := preprocessSpatialSpeech(left, right, 48000)
	if out.sampleRate != 16000 || len(out.samples) != 16000*seconds {
		t.Fatalf("空间预处理输出 = %d Hz / %d 样本", out.sampleRate, len(out.samples))
	}
	if peak := testPeak(out.samples); peak == 0 || peak > speechPeakLimit+1e-5 {
		t.Fatalf("空间预处理后峰值 = %v", peak)
	}
}

func TestReadSpeechWAVSupportsStereo(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stereo.wav")
	const frames = 4
	buf := make([]byte, 44+frames*4)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(buf)-8))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 2)
	binary.LittleEndian.PutUint32(buf[24:28], 48000)
	binary.LittleEndian.PutUint32(buf[28:32], 48000*4)
	binary.LittleEndian.PutUint16(buf[32:34], 4)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], frames*4)
	for i := 0; i < frames; i++ {
		binary.LittleEndian.PutUint16(buf[44+i*4:], uint16(int16(math.Round(float64(i)*1000))))
		binary.LittleEndian.PutUint16(buf[46+i*4:], uint16(int16(-float64(i)*1000)))
	}
	if err := os.WriteFile(path, buf, 0600); err != nil {
		t.Fatal(err)
	}
	wav, err := readSpeechWAV(path)
	if err != nil {
		t.Fatalf("readSpeechWAV: %v", err)
	}
	if wav.sampleRate != 48000 || len(wav.channels) != 2 || len(wav.channels[0]) != frames {
		t.Fatalf("解析结果异常: rate=%d channels=%d", wav.sampleRate, len(wav.channels))
	}
	if wav.channels[0][2] != 2000.0/32768 || wav.channels[1][2] != -2000.0/32768 {
		t.Fatalf("立体声样本解码异常: L=%v R=%v", wav.channels[0][2], wav.channels[1][2])
	}
	if _, err := readPCM16WAV(path); err == nil {
		t.Fatal("单声道兼容入口应拒绝双声道 WAV")
	}
}
