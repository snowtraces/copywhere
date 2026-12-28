package wailsui

import (
	"math"
	"testing"
)

func testSine(rate, hz int, amp float64, count int) []float32 {
	out := make([]float32, count)
	for i := range out {
		out[i] = float32(amp * math.Sin(2*math.Pi*float64(hz)*float64(i)/float64(rate)))
	}
	return out
}

func testRMS(samples []float32) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, sample := range samples {
		sum += float64(sample) * float64(sample)
	}
	return math.Sqrt(sum / float64(len(samples)))
}

func testPeak(samples []float32) float64 {
	peak := 0.0
	for _, sample := range samples {
		if v := math.Abs(float64(sample)); v > peak {
			peak = v
		}
	}
	return peak
}

// testSpeechLike 生成带停顿的轻声“语音”：200/500 Hz 谐波，有效段幅度 0.006，
// 远低于正常麦克风录音但高于数字静音与绝对门限。
func testSpeechLike(rate, count int, amp float64) []float32 {
	out := make([]float32, count)
	for i := range out {
		ms := i * 1000 / rate
		// 每 600 ms 一个音节（360 ms 发声 + 240 ms 停顿），模拟词间停顿。
		if ms%600 >= 360 {
			continue
		}
		t := float64(i) / float64(rate)
		envelope := 0.55 + 0.45*math.Sin(2*math.Pi*3.1*t)
		wave := 0.7*math.Sin(2*math.Pi*220*t) + 0.3*math.Sin(2*math.Pi*660*t)
		out[i] = float32(amp * envelope * wave)
	}
	return out
}

func TestResampleSpeechTo16kPreservesDurationAndPassband(t *testing.T) {
	for _, tc := range []struct {
		name string
		rate int
	}{
		{name: "48000", rate: 48000},
		{name: "44100", rate: 44100},
		{name: "32000", rate: 32000},
		{name: "96000", rate: 96000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seconds := 2
			in := testSine(tc.rate, 1000, 0.2, tc.rate*seconds)
			got := resampleSpeechTo16k(in, tc.rate)
			if want := 16000 * seconds; len(got) != want {
				t.Fatalf("重采样后长度 = %d，期望 %d", len(got), want)
			}
			ratio := testRMS(got) / testRMS(in)
			if ratio < 0.96 || ratio > 1.04 {
				t.Fatalf("1 kHz 通带增益 = %.4f，期望接近 1", ratio)
			}
		})
	}
}

func TestResampleSpeechTo16kRejectsAboveNyquistBeforeDecimation(t *testing.T) {
	// 48k 下的 10 kHz 若按“每 3 个样本取 1 个”抽取，会混叠成 6 kHz 语音带内信号。
	// 抗混叠重采样必须把它压到远低于语音电平，而不是直接漏进 16k 音频。
	in := testSine(48000, 10000, 0.5, 48000)
	got := resampleSpeechTo16k(in, 48000)
	ratio := testRMS(got) / testRMS(in)
	if ratio > 0.01 {
		t.Fatalf("10 kHz 混叠分量仍为输入的 %.2f%%（期望 < 1%%）", ratio*100)
	}
}

func TestResampleSpeechTo16kKeeps16kInputUnchanged(t *testing.T) {
	in := testSpeechLike(16000, 16000, 0.01)
	got := resampleSpeechTo16k(in, 16000)
	if len(got) != len(in) {
		t.Fatalf("16 kHz 输入不应改变长度：%d != %d", len(got), len(in))
	}
	for i := range in {
		if got[i] != in[i] {
			t.Fatalf("16 kHz 输入样本[%d]被改写：%v != %v", i, got[i], in[i])
		}
	}
	got[0] = 99
	if in[0] == 99 {
		t.Fatal("重采样返回的切片与输入共享底层数组，调用方修改会污染原始录音")
	}
}

func TestResampleSpeechTo16kHasAtLeastOneSampleForTinyInput(t *testing.T) {
	got := resampleSpeechTo16k([]float32{0.25}, 96000)
	if len(got) != 1 {
		t.Fatalf("极短输入重采样后长度 = %d，期望 1", len(got))
	}
	if peak := testPeak(got); math.IsNaN(peak) || peak <= 0 || peak > 0.25 {
		t.Fatalf("极短输入重采样后幅度 = %v，期望有限且在 (0, 0.25]", peak)
	}
}

func TestPreprocessSpeechRemovesDCOffset(t *testing.T) {
	in := make([]float32, 16000)
	for i := range in {
		in[i] = 0.2
	}
	got := preprocessSpeechWave(speechWave{sampleRate: 16000, samples: in})
	if peak := testPeak(got.samples); peak > 0.002 {
		t.Fatalf("直流偏置处理后峰值 = %.5f，期望已衰减到接近 0", peak)
	}
}

func TestNormalizeSpeechLevelBoostsQuietSpeech(t *testing.T) {
	// 输入有效语音 RMS 约 0.003，目标约为 0.1（-20 dBFS）。
	in := testSpeechLike(16000, 16000, 0.006)
	before := testRMS(in)
	if before > 0.01 {
		t.Fatalf("测试夹具不够轻：RMS=%.4f", before)
	}
	got := normalizeSpeechLevel(in)
	after := testRMS(got)
	if after < before*6 {
		t.Fatalf("轻声语音未被明显放大：%.5f -> %.5f", before, after)
	}
	if peak := testPeak(got); peak > speechPeakLimit+1e-6 {
		t.Fatalf("归一化后峰值 = %.4f，超过保护上限 %.2f", peak, speechPeakLimit)
	}
}

func TestNormalizeSpeechLevelLeavesDigitalSilenceAlone(t *testing.T) {
	in := make([]float32, 16000)
	got := normalizeSpeechLevel(in)
	if peak := testPeak(got); peak != 0 {
		t.Fatalf("数字静音不应被放大，峰值 = %v", peak)
	}
}

func TestNormalizeSpeechLevelCapsBoostAtMaxGain(t *testing.T) {
	in := testSine(16000, 440, 0.001, 16000)
	before := testRMS(in)
	got := normalizeSpeechLevel(in)
	ratio := testRMS(got) / before
	if ratio < speechMaxGain-0.01 || ratio > speechMaxGain+0.01 {
		t.Fatalf("补偿增益 = %.2f，期望被限制在 %.0f 倍最大增益", ratio, speechMaxGain)
	}
}

func TestNormalizeSpeechLevelLeavesSubThresholdSignalAlone(t *testing.T) {
	in := testSine(16000, 440, 0.0004, 16000)
	before := testRMS(in)
	got := normalizeSpeechLevel(in)
	if after := testRMS(got); math.Abs(after-before) > 1e-9 {
		t.Fatalf("低于绝对门限的底噪不应被放大：%.6f -> %.6f", before, after)
	}
}

func TestNormalizeSpeechLevelCapsBoostAndProtectsPeak(t *testing.T) {
	// 单样本尖峰不能被当作“语音很轻”，否则会把整段录音拉爆。
	in := testSpeechLike(16000, 16000, 0.01)
	in[8000] = 0.9
	inPeak := testPeak(in)
	got := normalizeSpeechLevel(in)
	if peak := testPeak(got); peak > speechPeakLimit+1e-6 {
		t.Fatalf("尖峰输入归一化后峰值 = %.4f，超过上限", peak)
	}
	if ratio := testPeak(got) / inPeak; ratio > speechPeakLimit/inPeak+0.01 {
		t.Fatalf("峰值保护失效：输入峰值 %.3f，输出峰值 %.3f", inPeak, testPeak(got))
	}
}

func TestNormalizeSpeechLevelDoesNotAttenuateOrClipNormalSpeech(t *testing.T) {
	in := testSine(16000, 440, 0.8, 16000)
	before := testRMS(in)
	got := normalizeSpeechLevel(in)
	if peak := testPeak(got); peak > speechPeakLimit+1e-6 {
		t.Fatalf("正常响度语音被放大削波，峰值 = %.4f", peak)
	}
	if after := testRMS(got); after < before*0.999 {
		t.Fatalf("正常响度语音不应被衰减：%.4f -> %.4f", before, after)
	}
}

func TestPreprocessSpeechResamplesAndNormalizesForRecognition(t *testing.T) {
	seconds := 2
	in := testSpeechLike(48000, 48000*seconds, 0.006)
	originalFirst := in[0]
	got := preprocessSpeechWave(speechWave{sampleRate: 48000, samples: in})
	if got.sampleRate != 16000 {
		t.Fatalf("预处理后采样率 = %d，期望 16000", got.sampleRate)
	}
	if len(got.samples) != 16000*seconds {
		t.Fatalf("预处理后长度 = %d，期望 %d", len(got.samples), 16000*seconds)
	}
	if in[0] != originalFirst {
		t.Fatal("预处理不应修改原始录音切片")
	}
	if rms := testRMS(got.samples); rms < 0.02 || rms < testRMS(in)*6 {
		t.Fatalf("48 kHz 轻声输入预处理后 RMS 仅 %.4f，未达到预期的可识别电平", rms)
	}
	if peak := testPeak(got.samples); peak > speechPeakLimit+1e-5 {
		t.Fatalf("预处理后峰值 = %.4f，超过保护上限", peak)
	}
}

func TestPrepareSpeechForRecognizerOffUsesLegacyNearestNeighbor(t *testing.T) {
	in := make([]float32, 12)
	for i := range in {
		in[i] = float32(i + 1)
	}
	got := prepareSpeechForRecognizer(speechWave{sampleRate: 48000, samples: in}, false)
	if got.sampleRate != 16000 {
		t.Fatalf("旧链路输出采样率 = %d，期望 16000", got.sampleRate)
	}
	want := []float32{1, 4, 7, 10}
	if len(got.samples) != len(want) {
		t.Fatalf("旧链路输出长度 = %d，期望 %d", len(got.samples), len(want))
	}
	for i := range want {
		if got.samples[i] != want[i] {
			t.Fatalf("旧链路输出[%d] = %v，期望 %v（按旧版每 3 个样本取 1 个）", i, got.samples[i], want[i])
		}
	}
}

func TestPrepareSpeechForRecognizerOffSkipsLevelNormalization(t *testing.T) {
	in := testSpeechLike(16000, 16000, 0.006)
	before := testRMS(in)
	got := prepareSpeechForRecognizer(speechWave{sampleRate: 16000, samples: in}, false)
	if after := testRMS(got.samples); after != before {
		t.Fatalf("关闭预处理后不应做响度归一：%.6f -> %.6f", before, after)
	}
}
