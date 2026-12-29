package wailsui

import (
	"fmt"
	"math"
	"os"
)

const (
	spatialFFTSize     = 512
	spatialHopSize     = 256
	spatialMaxLag      = 24
	spatialMaskFloor   = 0.05
	spatialCoherenceLo = 0.15
	spatialCoherenceHi = 0.70
)

// speechWAVChannels 是解码后的多声道 PCM WAV。语音空间筛选最多使用双声道。
type speechWAVChannels struct {
	sampleRate int
	channels   [][]float32
}

// readSpeechWAV 读取 16 位 PCM WAV，保留 1~2 个声道。浮点样本归一到 [-1,1)。
func readSpeechWAV(path string) (speechWAVChannels, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return speechWAVChannels{}, err
	}
	if len(data) < 44 || string(data[:4]) != "RIFF" || string(data[12:16]) != "fmt " || string(data[8:12]) != "WAVE" {
		return speechWAVChannels{}, fmt.Errorf("录音 WAV 格式无效")
	}
	var format, channels, bits uint16
	var rate uint32
	var pcm []byte
	for at := 12; at+8 <= len(data); {
		name := string(data[at : at+4])
		size := int(uint32(data[at+4]) | uint32(data[at+5])<<8 | uint32(data[at+6])<<16 | uint32(data[at+7])<<24)
		start := at + 8
		if size < 0 || start+size > len(data) {
			return speechWAVChannels{}, fmt.Errorf("录音 WAV 数据截断")
		}
		chunk := data[start : start+size]
		switch name {
		case "fmt ":
			if len(chunk) < 16 {
				return speechWAVChannels{}, fmt.Errorf("WAV fmt 区块无效")
			}
			format = uint16(chunk[0]) | uint16(chunk[1])<<8
			channels = uint16(chunk[2]) | uint16(chunk[3])<<8
			rate = uint32(chunk[4]) | uint32(chunk[5])<<8 | uint32(chunk[6])<<16 | uint32(chunk[7])<<24
			bits = uint16(chunk[14]) | uint16(chunk[15])<<8
		case "data":
			pcm = chunk
		}
		at = start + size + size%2
	}
	if format != 1 || (channels != 1 && channels != 2) || bits != 16 || rate == 0 || len(pcm) < 2 || len(pcm)%2 != 0 {
		return speechWAVChannels{}, fmt.Errorf("录音需为 16 位单声道或双声道 PCM WAV")
	}
	channelCount := int(channels)
	if len(pcm)%(channelCount*2) != 0 {
		return speechWAVChannels{}, fmt.Errorf("WAV 样本长度无效")
	}
	frames := len(pcm) / (channelCount * 2)
	out := speechWAVChannels{sampleRate: int(rate), channels: make([][]float32, channelCount)}
	for c := range out.channels {
		out.channels[c] = make([]float32, frames)
	}
	for i := 0; i < frames; i++ {
		for c := 0; c < channelCount; c++ {
			off := (i*channelCount + c) * 2
			v := int16(uint16(pcm[off]) | uint16(pcm[off+1])<<8)
			out.channels[c][i] = float32(v) / 32768
		}
	}
	return out, nil
}

// preprocessSpatialSpeech 把双麦录音融合成单声道 16 kHz：
// 两路都先做同样的去直流/带限重采样，再用主导互相关方向做相位对齐与方向掩模，
// 同时用双声道相干性压低弥散/混响成分，最后做与单麦相同的响度归一。
func preprocessSpatialSpeech(a, b []float32, sampleRate int) speechWave {
	out := speechWave{sampleRate: speechSampleRate}
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	if n == 0 || sampleRate <= 0 {
		return out
	}
	ca := append([]float32(nil), a[:n]...)
	cb := append([]float32(nil), b[:n]...)
	removeSpeechLowFrequency(ca, sampleRate)
	removeSpeechLowFrequency(cb, sampleRate)
	ca = resampleSpeechTo16k(ca, sampleRate)
	cb = resampleSpeechTo16k(cb, sampleRate)
	m := len(ca)
	if len(cb) < m {
		m = len(cb)
	}
	if m == 0 {
		return out
	}
	out.samples = normalizeSpeechLevel(spatialFilterSpeech(ca[:m], cb[:m]))
	return out
}

func spatialWindow(n int) []float32 {
	w := make([]float32, n)
	for i := range w {
		w[i] = float32(math.Sqrt(0.5 * (1 - math.Cos(2*math.Pi*float64(i)/float64(n)))))
	}
	return w
}

// estimateSpatialLag 在 ±maxLag 个样本内找使两路最相似的时移（正数表示 b 比 a 晚到）。
// 返回归一化相关峰值作为置信度。决定方向的是整段录音中占主导的相关成分，适合
// “按住快捷键后由最近的人先说”的 push-to-talk 场景，而不是可靠的物理测距。
func estimateSpatialLag(a, b []float32, maxLag int) (float64, float64) {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	if n == 0 || maxLag < 0 {
		return 0, 0
	}
	if maxLag*2+1 > n {
		maxLag = (n - 1) / 2
	}
	score := make([]float64, 2*maxLag+1)
	best := -2.0
	bestIdx := maxLag
	for k := -maxLag; k <= maxLag; k++ {
		var sum, ea, eb float64
		start, end := 0, n
		if k < 0 {
			start = -k
		} else if k > 0 {
			end = n - k
		}
		for i := start; i < end; i++ {
			x, y := float64(a[i]), float64(b[i+k])
			sum += x * y
			ea += x * x
			eb += y * y
		}
		s := 0.0
		if ea > 1e-20 && eb > 1e-20 {
			s = sum / math.Sqrt(ea*eb)
		}
		score[k+maxLag] = s
		if s > best {
			best, bestIdx = s, k+maxLag
		}
	}
	lag := float64(bestIdx - maxLag)
	if bestIdx > 0 && bestIdx < len(score)-1 {
		y0, y1, y2 := score[bestIdx-1], score[bestIdx], score[bestIdx+1]
		den := y0 - 2*y1 + y2
		if math.Abs(den) > 1e-12 {
			lag += 0.5 * (y0 - y2) / den
		}
	}
	if best < 0 {
		best = 0
	}
	return lag, best
}

// spatialFilterSpeech 是双麦方向+相干性后置滤波的原型实现。
// 1. 先把 b 按主导时移对齐到 a（频域旋转相位）；2. 估计两路复相干；
// 3. 对偏离主导方向的时频点、以及两路不相干的时频点做软衰减；
// 4. sqrt-Hann 窗、50% 重叠 STFT 重建。
func spatialFilterSpeech(a, b []float32) []float32 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	if n == 0 {
		return nil
	}
	lag, confidence := estimateSpatialLag(a, b, spatialMaxLag)
	if confidence < 0.10 {
		// 没有稳定方向时退化为普通相干门控，不做方向性衰减。
		lag = 0
	}
	window := spatialWindow(spatialFFTSize)
	out := make([]float64, n)
	bins := spatialFFTSize/2 + 1
	s00 := make([]float64, bins)
	s11 := make([]float64, bins)
	s01r := make([]float64, bins)
	s01i := make([]float64, bins)
	initialized := false
	const alpha = 0.75

	for start := 0; start < n; start += spatialHopSize {
		x0 := make([]complex128, spatialFFTSize)
		x1 := make([]complex128, spatialFFTSize)
		for i := 0; i < spatialFFTSize && start+i < n; i++ {
			w := float64(window[i])
			x0[i] = complex(float64(a[start+i])*w, 0)
			x1[i] = complex(float64(b[start+i])*w, 0)
		}
		spatialFFT(x0, false)
		spatialFFT(x1, false)
		spectrum := make([]complex128, spatialFFTSize)
		for k := 0; k < bins; k++ {
			p0 := real(x0[k])*real(x0[k]) + imag(x0[k])*imag(x0[k])
			p1 := real(x1[k])*real(x1[k]) + imag(x1[k])*imag(x1[k])
			cr := real(x0[k])*real(x1[k]) + imag(x0[k])*imag(x1[k])
			ci := imag(x0[k])*real(x1[k]) - real(x0[k])*imag(x1[k])
			if !initialized {
				s00[k], s11[k], s01r[k], s01i[k] = p0, p1, cr, ci
			} else {
				s00[k] = alpha*s00[k] + (1-alpha)*p0
				s11[k] = alpha*s11[k] + (1-alpha)*p1
				s01r[k] = alpha*s01r[k] + (1-alpha)*cr
				s01i[k] = alpha*s01i[k] + (1-alpha)*ci
			}
			mag2 := s01r[k]*s01r[k] + s01i[k]*s01i[k]
			coherence := 0.0
			if s00[k] > 0 && s11[k] > 0 {
				coherence = math.Sqrt(mag2 / (s00[k] * s11[k]))
			}
			cohGain := (coherence - spatialCoherenceLo) / (spatialCoherenceHi - spatialCoherenceLo)
			cohGain = math.Max(0, math.Min(1, cohGain))

			dirGain := 1.0
			if confidence >= 0.10 && k >= 2 && k < bins-1 {
				expected := 2 * math.Pi * float64(k) * lag / float64(spatialFFTSize)
				phase := math.Atan2(s01i[k], s01r[k]) - expected
				dir := 0.5 * (1 + math.Cos(phase))
				dirGain = spatialMaskFloor + (1-spatialMaskFloor)*math.Pow(dir, 1.5)
			}
			gain := dirGain * cohGain
			if gain < spatialMaskFloor {
				gain = spatialMaskFloor
			}
			if confidence < 0.10 {
				gain = math.Max(spatialMaskFloor, cohGain)
			}

			theta := 2 * math.Pi * float64(k) * lag / float64(spatialFFTSize)
			aligned1 := x1[k] * complex(math.Cos(theta), math.Sin(theta))
			beam := (x0[k] + aligned1) * 0.5
			spectrum[k] = beam * complex(gain, 0)
			if k > 0 && k < spatialFFTSize/2 {
				spectrum[spatialFFTSize-k] = complex(real(spectrum[k]), -imag(spectrum[k]))
			}
		}
		initialized = true
		spatialFFT(spectrum, true)
		for i := 0; i < spatialFFTSize && start+i < n; i++ {
			out[start+i] += real(spectrum[i]) * float64(window[i])
		}
	}
	result := make([]float32, n)
	for i := range result {
		result[i] = float32(out[i])
	}
	return result
}

// spatialFFT 是原地 radix-2 Cooley-Tukey FFT；只作为双麦空间滤波器的私有实现，
// 不引入第三方 DSP 依赖。forward 使用标准负指数，inverse 使用正指数并除以 N。
func spatialFFT(a []complex128, inverse bool) {
	n := len(a)
	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		if i < j {
			a[i], a[j] = a[j], a[i]
		}
	}
	for length := 2; length <= n; length <<= 1 {
		angle := -2 * math.Pi / float64(length)
		if inverse {
			angle = -angle
		}
		wlen := complex(math.Cos(angle), math.Sin(angle))
		for i := 0; i < n; i += length {
			w := complex(1, 0)
			for j := 0; j < length/2; j++ {
				u := a[i+j]
				v := a[i+j+length/2] * w
				a[i+j] = u + v
				a[i+j+length/2] = u - v
				w *= wlen
			}
		}
	}
	if inverse {
		inv := complex(1/float64(n), 0)
		for i := range a {
			a[i] *= inv
		}
	}
}
