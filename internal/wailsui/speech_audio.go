package wailsui

import "math"

const (
	// speechSampleRate 是 SenseVoice 的特征采样率，所有预处理后的音频都输出为该采样率。
	speechSampleRate = 16000
	// speechTargetRMS 约等于 -20 dBFS，是轻声录音归一化的目标有效值。
	speechTargetRMS = 0.10
	// speechMaxGain 限制补偿增益为约 +24 dB，避免把极低电平的底噪放大成“语音”。
	speechMaxGain = 16.0
	// speechPeakLimit 留出约 -0.35 dBFS 的峰值余量，防止 16 位 PCM 编码削波。
	speechPeakLimit = 0.96
	// speechMinActiveRMS 以下的信号不补偿：安静房间的底噪通常在 -60 dBFS 以下。
	speechMinActiveRMS = 0.0005
	// speechHighPassHz 去掉直流偏置与话筒隆隆声，低于人声基频。
	speechHighPassHz = 30.0

	speechResampleHalfWidth = 24
	speechResamplePhases    = 1024
	// speechResampleCutoff 是抗混叠低通的 Nyquist 归一化截止频率，过渡带留给后续衰减。
	speechResampleCutoff = 0.90
)

// prepareSpeechForRecognizer 根据设置选择增强链路或旧链路。关闭预处理时保持
// 与改动前一致的最近邻 16 kHz 抽样、不做任何滤波/归一，供用户 A/B 对比。
func prepareSpeechForRecognizer(wave speechWave, preprocess bool) speechWave {
	if !preprocess {
		return legacySpeechWaveForRecognizer(wave)
	}
	return preprocessSpeechWave(wave)
}

func legacySpeechWaveForRecognizer(wave speechWave) speechWave {
	out := speechWave{sampleRate: speechSampleRate}
	if len(wave.samples) == 0 {
		out.samples = []float32{0}
		return out
	}
	if wave.sampleRate <= 0 {
		return out
	}
	count := int(math.Floor(float64(len(wave.samples)) * float64(speechSampleRate) / float64(wave.sampleRate)))
	if count < 1 {
		count = 1
	}
	out.samples = make([]float32, count)
	for i := range out.samples {
		index := int(math.Floor(float64(i) * float64(wave.sampleRate) / float64(speechSampleRate)))
		if index >= len(wave.samples) {
			index = len(wave.samples) - 1
		}
		out.samples[i] = wave.samples[index]
	}
	return out
}

// preprocessSpeechWave 在送入识别器前对录音做保守的前端处理：
//  1. 按原始采样率高通滤波，去掉直流偏置和超低频噪声；
//  2. 用带限 sinc 插值重采样到 16 kHz，避免直接把高频混叠折回语音频段；
//  3. 按有效语音的 RMS 提升过低电平并保护峰值，正常响度不做衰减。
//
// 不改变原始输入切片；返回的 speechWave 始终是 16 kHz。
func preprocessSpeechWave(wave speechWave) speechWave {
	out := speechWave{sampleRate: speechSampleRate}
	if len(wave.samples) == 0 || wave.sampleRate <= 0 {
		return out
	}
	samples := append([]float32(nil), wave.samples...)
	removeSpeechLowFrequency(samples, wave.sampleRate)
	out.samples = normalizeSpeechLevel(resampleSpeechTo16k(samples, wave.sampleRate))
	return out
}

// removeSpeechLowFrequency 是一阶高通（DC blocker），在原始采样率上去掉直流与
// 30 Hz 以下隆隆声。语音内容和 16 kHz 重采样都不依赖这些频率。
func removeSpeechLowFrequency(samples []float32, sampleRate int) {
	if len(samples) == 0 || sampleRate <= 0 {
		return
	}
	// 先减掉整段均值：恒定直流输入会直接变成零，不会在起始处留下高通瞬态，
	// 被后面的响度归一误当成轻声语音放大。
	var mean float64
	for _, sample := range samples {
		mean += float64(sample)
	}
	mean /= float64(len(samples))
	for i := range samples {
		samples[i] = float32(float64(samples[i]) - mean)
	}
	r := math.Exp(-2 * math.Pi * speechHighPassHz / float64(sampleRate))
	var prevIn, prevOut float64
	for i, sample := range samples {
		in := float64(sample)
		out := in - prevIn + r*prevOut
		prevIn = in
		prevOut = out
		samples[i] = float32(out)
	}
}

// resampleSpeech 使用 Hann 窗 sinc 带限插值重采样。下采样的滤波器截止频率
// 跟随目标 Nyquist 同步降低，先滤掉高频再抽样，而不是直接丢弃样本造成混叠。
func resampleSpeech(samples []float32, fromRate, toRate int) []float32 {
	if len(samples) == 0 {
		return nil
	}
	if fromRate == toRate {
		return append([]float32(nil), samples...)
	}
	if fromRate <= 0 || toRate <= 0 {
		return nil
	}

	ratio := float64(toRate) / float64(fromRate)
	outLen := int(math.Round(float64(len(samples)) * ratio))
	if outLen < 1 {
		outLen = 1
	}
	kernel := newSpeechResampleKernel(ratio)
	taps := kernel.taps
	radius := kernel.halfWidth
	out := make([]float32, outLen)
	for i := range out {
		pos := float64(i) / ratio
		base := int(math.Floor(pos))
		frac := pos - float64(base)
		phase := int(frac*speechResamplePhases + 0.5)
		if phase >= speechResamplePhases {
			phase = 0
			base++
		}
		weights := kernel.weights[phase*taps : (phase+1)*taps]
		var sum float64
		for k := -radius; k <= radius; k++ {
			idx := base + k
			if idx < 0 || idx >= len(samples) {
				continue
			}
			sum += float64(samples[idx]) * float64(weights[k+radius])
		}
		out[i] = float32(sum)
	}
	return out
}

func resampleSpeechTo16k(samples []float32, sampleRate int) []float32 {
	return resampleSpeech(samples, sampleRate, speechSampleRate)
}

type speechResampleKernel struct {
	halfWidth int
	taps      int
	weights   []float32
}

func newSpeechResampleKernel(ratio float64) speechResampleKernel {
	// ratio 是输出采样率 / 输入采样率；只在下采样时降低截止频率。
	cutoff := speechResampleCutoff * math.Min(1, ratio)
	radius := speechResampleHalfWidth
	taps := radius*2 + 1
	weights := make([]float32, speechResamplePhases*taps)
	for phase := 0; phase < speechResamplePhases; phase++ {
		frac := float64(phase) / float64(speechResamplePhases)
		row := weights[phase*taps : (phase+1)*taps]
		var sum float64
		for k := -radius; k <= radius; k++ {
			t := float64(k) - frac
			v := 0.0
			if t > -float64(radius) && t < float64(radius) {
				arg := math.Pi * cutoff * t
				sinc := 1.0
				if arg != 0 {
					sinc = math.Sin(arg) / arg
				}
				window := 0.5 * (1 + math.Cos(math.Pi*t/float64(radius)))
				v = cutoff * sinc * window
			}
			row[k+radius] = float32(v)
			sum += v
		}
		for j := range row {
			row[j] = float32(float64(row[j]) / sum)
		}
	}
	return speechResampleKernel{halfWidth: radius, taps: taps, weights: weights}
}

// normalizeSpeechLevel 对 16 kHz 语音做静态增益归一化。只统计“像语音”的活动帧
// （相对最响帧不低于约 -12 dB），以免首尾静音或长停顿拉低 RMS 导致过度放大；
// 低于绝对门限的信号、以及已足够响的信号都原样返回。峰值超过上限时降低增益，
// 绝不通过削波或软失真换取响度。samples 会被原地改写，并返回同一底层切片。
func normalizeSpeechLevel(samples []float32) []float32 {
	if len(samples) == 0 {
		return samples
	}
	const frameSize = speechSampleRate / 50 // 20 ms
	frames := (len(samples) + frameSize - 1) / frameSize
	frameRMS := make([]float64, 0, frames)
	maxFrameRMS := 0.0
	for start := 0; start < len(samples); start += frameSize {
		end := start + frameSize
		if end > len(samples) {
			end = len(samples)
		}
		var sum float64
		for _, sample := range samples[start:end] {
			sum += float64(sample) * float64(sample)
		}
		rms := math.Sqrt(sum / float64(end-start))
		frameRMS = append(frameRMS, rms)
		if rms > maxFrameRMS {
			maxFrameRMS = rms
		}
	}
	if maxFrameRMS < speechMinActiveRMS {
		return samples
	}

	activeThreshold := math.Max(speechMinActiveRMS, maxFrameRMS*0.25)
	var energy float64
	var activeSamples int
	for i, start := 0, 0; start < len(samples); i, start = i+1, start+frameSize {
		if frameRMS[i] < activeThreshold {
			continue
		}
		end := start + frameSize
		if end > len(samples) {
			end = len(samples)
		}
		for _, sample := range samples[start:end] {
			energy += float64(sample) * float64(sample)
		}
		activeSamples += end - start
	}
	if activeSamples == 0 {
		return samples
	}
	activeRMS := math.Sqrt(energy / float64(activeSamples))
	if activeRMS >= speechTargetRMS {
		return samples
	}
	gain := math.Min(speechTargetRMS/activeRMS, speechMaxGain)
	peak := 0.0
	for _, sample := range samples {
		if v := math.Abs(float64(sample)); v > peak {
			peak = v
		}
	}
	if peak > 0 {
		gain = math.Min(gain, speechPeakLimit/peak)
	}
	if gain <= 1 {
		return samples
	}
	for i := range samples {
		samples[i] = float32(float64(samples[i]) * gain)
	}
	return samples
}
