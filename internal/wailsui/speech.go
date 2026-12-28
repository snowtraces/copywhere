//go:build windows

package wailsui

import (
	"archive/tar"
	"compress/bzip2"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// 固定到 2026-12 ModelScope 上已核验的提交，不能跟随可变的 master。
	senseVoiceRevision = "86e8419945232992ca39d11fe98ede736531b977"

	senseVoiceModelURL     = "https://www.modelscope.cn/api/v1/models/xiaowangge/sherpa-onnx-sense-voice-small/repo?Revision=" + senseVoiceRevision + "&FilePath=model_q8.onnx"
	senseVoiceTokensURL    = "https://www.modelscope.cn/api/v1/models/xiaowangge/sherpa-onnx-sense-voice-small/repo?Revision=" + senseVoiceRevision + "&FilePath=tokens.txt"
	senseVoiceModelSHA256  = "6887cdd6fc94c3e4cb5aea8b62dead45229643708d20b8ec8a4a736dfb45f6af"
	senseVoiceTokensSHA256 = "f449eb28dc567533d7fa59be34e2abca8784f771850c78a47fb731a31429a1dc"

	sherpaRuntimeName   = "sherpa-onnx-v1.13.8-win-x64-shared-MT-Release.tar.bz2"
	sherpaRuntimeSHA256 = "6dffdc715a4465b989446a6105265d2cb345e7101591a17d35534b6758f6e8df"
)

var speechAssetsMu sync.Mutex
var sherpaCallMu sync.Mutex

type speechFileStamp struct {
	size        int64
	modTimeNano int64
	sha256      string
}

var (
	speechFileCacheMu sync.Mutex
	speechFileCache   = map[string]speechFileStamp{}
)

func (s *Service) speechProgress(label string, current, total int64) {
	s.emitMu.RLock()
	fn := s.emit
	s.emitMu.RUnlock()
	if fn != nil {
		kind := "model"
		if label == "推理 DLL" {
			kind = "dll"
		}
		fn("cw:speech-progress", map[string]any{"kind": kind, "label": label, "current": current, "total": total})
	}
}

func speechAssetDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "copywhere"), nil
}

func speechAssetsStatus() SpeechAssetStatus {
	status := SpeechAssetStatus{}
	root, err := speechAssetDir()
	if err != nil {
		return status
	}
	modelDir := filepath.Join(root, "models", "SenseVoice-Small")
	modelPath := filepath.Join(modelDir, "model.int8.onnx")
	tokensPath := filepath.Join(modelDir, "tokens.txt")
	modelOK := speechFileMatches(modelPath, senseVoiceModelSHA256, 10<<20)
	tokensOK := speechFileMatches(tokensPath, senseVoiceTokensSHA256, 1001)
	if modelOK {
		if info, err := os.Stat(modelPath); err == nil {
			status.ModelBytes += info.Size()
		}
	}
	if tokensOK {
		if info, err := os.Stat(tokensPath); err == nil {
			status.ModelBytes += info.Size()
		}
	}
	status.ModelReady = modelOK && tokensOK
	for _, name := range []string{"onnxruntime.dll", "sherpa-onnx-c-api.dll", "sherpa-onnx-cxx-api.dll"} {
		if info, err := os.Stat(filepath.Join(root, "dll", name)); err == nil && info.Size() > 100_000 {
			status.DLLFiles++
			status.DLLBytes += info.Size()
		}
	}
	status.DLLReady = status.DLLFiles == 3
	return status
}

// PrepareSpeechAssets downloads only missing/invalid SenseVoice and sherpa DLL files.
func (s *Service) PrepareSpeechAssets() error {
	speechAssetsMu.Lock()
	defer speechAssetsMu.Unlock()
	root, err := speechAssetDir()
	if err != nil {
		return fmt.Errorf("无法定位语音资源目录: %w", err)
	}
	modelDir := filepath.Join(root, "models", "SenseVoice-Small")
	dllDir := filepath.Join(root, "dll")
	if err := os.MkdirAll(modelDir, 0755); err != nil {
		return err
	}
	if err := os.MkdirAll(dllDir, 0755); err != nil {
		return err
	}
	modelPath := filepath.Join(modelDir, "model.int8.onnx")
	tokensPath := filepath.Join(modelDir, "tokens.txt")
	if !speechFileMatches(tokensPath, senseVoiceTokensSHA256, 1001) {
		if err := downloadSpeechFile(s, tokensPath, senseVoiceTokensURL, "词表", 1001, senseVoiceTokensSHA256); err != nil {
			return fmt.Errorf("从魔塔社区下载词表失败: %w", err)
		}
	}
	if !speechFileMatches(modelPath, senseVoiceModelSHA256, 10<<20) {
		if err := downloadSpeechFile(s, modelPath, senseVoiceModelURL, "模型", 10<<20, senseVoiceModelSHA256); err != nil {
			return fmt.Errorf("从魔塔社区下载模型失败: %w", err)
		}
	}
	for _, dll := range []string{"onnxruntime.dll", "sherpa-onnx-c-api.dll", "sherpa-onnx-cxx-api.dll"} {
		if info, err := os.Stat(filepath.Join(dllDir, dll)); err == nil && info.Size() > 100_000 {
			continue
		}
		if err := downloadSherpaDLLs(s, dllDir); err != nil {
			return fmt.Errorf("下载 sherpa-onnx DLL 失败: %w", err)
		}
		break
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func rememberSpeechFile(path, sha string) {
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	speechFileCacheMu.Lock()
	speechFileCache[path] = speechFileStamp{
		size: info.Size(), modTimeNano: info.ModTime().UnixNano(), sha256: sha,
	}
	speechFileCacheMu.Unlock()
}

// speechFileMatches 是资源“可用”的唯一判定标准：状态页和下载前检查共用，
// 必须同时满足大小下限与固定 SHA-256，坏文件不能被当作已就绪。进程内按
// 文件大小+修改时间缓存已算过的摘要，避免每次识别都重新读取数百 MB 模型。
func speechFileMatches(path, wantSHA256 string, minSize int64) bool {
	info, err := os.Stat(path)
	if err != nil || info.Size() < minSize || wantSHA256 == "" {
		return false
	}
	modTimeNano := info.ModTime().UnixNano()
	speechFileCacheMu.Lock()
	cached, ok := speechFileCache[path]
	speechFileCacheMu.Unlock()
	if ok && cached.size == info.Size() && cached.modTimeNano == modTimeNano {
		return strings.EqualFold(cached.sha256, wantSHA256)
	}
	got, err := fileSHA256(path)
	if err != nil {
		return false
	}
	speechFileCacheMu.Lock()
	speechFileCache[path] = speechFileStamp{size: info.Size(), modTimeNano: modTimeNano, sha256: got}
	speechFileCacheMu.Unlock()
	return strings.EqualFold(got, wantSHA256)
}

func downloadSpeechFile(s *Service, path, url, label string, minSize int64, wantSHA256 string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %s", resp.Status)
	}
	tmp := path + ".download"
	defer os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	current, lastProgress := int64(0), time.Time{}
	buf := make([]byte, 128<<10)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			written, writeErr := f.Write(buf[:n])
			current += int64(written)
			if writeErr != nil {
				_ = f.Close()
				return writeErr
			}
			if time.Since(lastProgress) > 350*time.Millisecond {
				s.speechProgress(label, current, resp.ContentLength)
				lastProgress = time.Now()
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = f.Close()
			return readErr
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if current < minSize {
		return fmt.Errorf("下载文件不完整（%d 字节）", current)
	}
	gotSHA256, err := fileSHA256(tmp)
	if err != nil {
		return err
	}
	if !strings.EqualFold(gotSHA256, wantSHA256) {
		return fmt.Errorf("SHA-256 校验失败（期望 %s，实际 %s）", wantSHA256, gotSHA256)
	}
	_ = os.Remove(path)
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	rememberSpeechFile(path, gotSHA256)
	s.speechProgress(label, current, resp.ContentLength)
	return nil
}

func downloadSherpaDLLs(s *Service, root string) error {
	archivePath := filepath.Join(root, sherpaRuntimeName)
	defer os.Remove(archivePath)
	releaseURL := "https://github.com/k2-fsa/sherpa-onnx/releases/download/v1.13.8/" + sherpaRuntimeName
	urls := []string{
		releaseURL,
		"https://gh-proxy.com/" + releaseURL,
		"https://ghproxy.net/" + releaseURL,
		"https://ghfast.top/" + releaseURL,
	}
	var downloadErr error
	for _, url := range urls {
		if err := downloadSpeechFile(s, archivePath, url, "推理 DLL", 10<<20, sherpaRuntimeSHA256); err != nil {
			downloadErr = err
			continue
		}
		downloadErr = nil
		break
	}
	if downloadErr != nil {
		return fmt.Errorf("官方地址和镜像均失败：%w", downloadErr)
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	reader := tar.NewReader(bzip2.NewReader(f))
	wanted := map[string]bool{}
	for _, name := range []string{"onnxruntime.dll", "sherpa-onnx-c-api.dll", "sherpa-onnx-cxx-api.dll"} {
		info, statErr := os.Stat(filepath.Join(root, name))
		wanted[name] = statErr == nil && info.Size() > 100_000
	}
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.Base(header.Name)
		if _, ok := wanted[name]; !ok || wanted[name] || (header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA) {
			continue
		}
		dstPath := filepath.Join(root, name)
		dst, err := os.OpenFile(dstPath+".download", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		written, cpErr := io.Copy(dst, reader)
		closeErr := dst.Close()
		if cpErr != nil {
			return cpErr
		}
		if closeErr != nil {
			return closeErr
		}
		if written < 100_000 {
			return fmt.Errorf("DLL 文件不完整: %s", name)
		}
		_ = os.Remove(dstPath)
		if err := os.Rename(dstPath+".download", dstPath); err != nil {
			return err
		}
		wanted[name] = true
	}
	for name, found := range wanted {
		if !found {
			return fmt.Errorf("运行时压缩包缺少 %s", name)
		}
	}
	return nil
}

func (s *Service) RecognizeSpeech(audioBase64 string) (string, error) {
	if !s.SpeechInputEnabled() {
		return "", fmt.Errorf("语音输入未启用")
	}
	if err := s.PrepareSpeechAssets(); err != nil {
		return "", err
	}
	if len(audioBase64) > 32<<20 {
		return "", fmt.Errorf("录音过长，请分段输入")
	}
	data, err := base64.StdEncoding.DecodeString(audioBase64)
	if err != nil || len(data) < 44 {
		return "", fmt.Errorf("录音数据无效")
	}
	root, err := speechAssetDir()
	if err != nil {
		return "", err
	}
	wavPath := filepath.Join(os.TempDir(), fmt.Sprintf("copywhere-speech-%d.wav", time.Now().UnixNano()))
	defer os.Remove(wavPath)
	if err := os.WriteFile(wavPath, data, 0600); err != nil {
		return "", err
	}
	modelDir := filepath.Join(root, "models", "SenseVoice-Small")
	s.mu.Lock()
	preprocess := s.cfg.SpeechPreprocessOn()
	s.mu.Unlock()
	return runSenseVoice(filepath.Join(root, "dll"), filepath.Join(modelDir, "model.int8.onnx"), filepath.Join(modelDir, "tokens.txt"), wavPath, preprocess)
}

func runSenseVoice(dllDir, modelPath, tokensPath, wavPath string, preprocess bool) (string, error) {
	wave, err := readPCM16WAV(wavPath)
	if err != nil {
		return "", err
	}
	// 录音按设备原始采样率送入：重采样与抗混叠、去直流、轻声响度归一等预处理
	// 都在 Go 侧完成，避免浏览器直接丢弃样本造成混叠，也让 DSP 可被单元测试验证。
	// 设置页关闭后走旧链路（最近邻重采样、不归一），便于 A/B 对比实际识别效果。
	wave = prepareSpeechForRecognizer(wave, preprocess)
	sherpaCallMu.Lock()
	defer sherpaCallMu.Unlock()
	if err := windows.SetDllDirectory(dllDir); err != nil {
		return "", fmt.Errorf("设置语音 DLL 目录失败: %w", err)
	}
	defer windows.SetDllDirectory("")
	ort, err := windows.LoadDLL(filepath.Join(dllDir, "onnxruntime.dll"))
	if err != nil {
		return "", fmt.Errorf("加载 onnxruntime.dll 失败: %w", err)
	}
	defer ort.Release()
	dll, err := windows.LoadDLL(filepath.Join(dllDir, "sherpa-onnx-c-api.dll"))
	if err != nil {
		return "", fmt.Errorf("加载 sherpa-onnx-c-api.dll 失败: %w", err)
	}
	defer dll.Release()
	proc := func(name string) (*windows.Proc, error) { return dll.FindProc(name) }
	create, err := proc("SherpaOnnxCreateOfflineRecognizer")
	if err != nil {
		return "", err
	}
	destroyRecognizer, err := proc("SherpaOnnxDestroyOfflineRecognizer")
	if err != nil {
		return "", err
	}
	createStream, err := proc("SherpaOnnxCreateOfflineStream")
	if err != nil {
		return "", err
	}
	destroyStream, err := proc("SherpaOnnxDestroyOfflineStream")
	if err != nil {
		return "", err
	}
	accept, err := proc("SherpaOnnxAcceptWaveformOffline")
	if err != nil {
		return "", err
	}
	decode, err := proc("SherpaOnnxDecodeOfflineStream")
	if err != nil {
		return "", err
	}
	getResult, err := proc("SherpaOnnxGetOfflineStreamResult")
	if err != nil {
		return "", err
	}
	destroyResult, err := proc("SherpaOnnxDestroyOfflineRecognizerResult")
	if err != nil {
		return "", err
	}

	model := append([]byte(modelPath), 0)
	language := []byte("auto\x00")
	tokens := append([]byte(tokensPath), 0)
	provider := []byte("cpu\x00")
	config := make([]byte, 608)                       // C sizeof(SherpaOnnxOfflineRecognizerConfig), v1.13.8 x64.
	binary.LittleEndian.PutUint32(config[0:4], 16000) // feature sample rate
	binary.LittleEndian.PutUint32(config[4:8], 80)    // feature dimension
	putPtr := func(offset int, value []byte) {
		binary.LittleEndian.PutUint64(config[offset:offset+8], uint64(uintptr(unsafe.Pointer(&value[0]))))
	}
	putPtr(160, model)
	putPtr(168, language)
	binary.LittleEndian.PutUint32(config[176:180], 1) // SenseVoice ITN
	putPtr(104, tokens)
	binary.LittleEndian.PutUint32(config[112:116], 2) // CPU threads
	putPtr(120, provider)

	rec, _, callErr := create.Call(uintptr(unsafe.Pointer(&config[0])))
	runtime.KeepAlive([][]byte{model, language, tokens, provider})
	runtime.KeepAlive(config)
	if rec == 0 {
		return "", fmt.Errorf("SenseVoice recognizer 创建失败: %v", callErr)
	}
	defer destroyRecognizer.Call(rec)
	stream, _, callErr := createStream.Call(rec)
	if stream == 0 {
		return "", fmt.Errorf("SenseVoice stream 创建失败: %v", callErr)
	}
	defer destroyStream.Call(stream)
	accept.Call(stream, uintptr(wave.sampleRate), uintptr(unsafe.Pointer(&wave.samples[0])), uintptr(len(wave.samples)))
	runtime.KeepAlive(wave.samples)
	decode.Call(rec, stream)
	result, _, _ := getResult.Call(stream)
	if result == 0 {
		return "", fmt.Errorf("SenseVoice 未返回识别结果")
	}
	defer destroyResult.Call(result)
	textPtr := *(*uintptr)(unsafe.Pointer(result))
	if textPtr == 0 {
		return "", nil
	}
	return strings.TrimSpace(windows.BytePtrToString((*byte)(unsafe.Pointer(textPtr)))), nil
}

type speechWave struct {
	sampleRate int
	samples    []float32
}

func readPCM16WAV(path string) (speechWave, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return speechWave{}, err
	}
	if len(data) < 44 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return speechWave{}, fmt.Errorf("录音 WAV 格式无效")
	}
	var format, channels, bits uint16
	var rate uint32
	var pcm []byte
	for at := 12; at+8 <= len(data); {
		name := string(data[at : at+4])
		size := int(binary.LittleEndian.Uint32(data[at+4 : at+8]))
		start := at + 8
		if size < 0 || start+size > len(data) {
			return speechWave{}, fmt.Errorf("录音 WAV 数据截断")
		}
		chunk := data[start : start+size]
		switch name {
		case "fmt ":
			if len(chunk) < 16 {
				return speechWave{}, fmt.Errorf("WAV fmt 区块无效")
			}
			format = binary.LittleEndian.Uint16(chunk[0:2])
			channels = binary.LittleEndian.Uint16(chunk[2:4])
			rate = binary.LittleEndian.Uint32(chunk[4:8])
			bits = binary.LittleEndian.Uint16(chunk[14:16])
		case "data":
			pcm = chunk
		}
		at = start + size + size%2
	}
	if format != 1 || channels != 1 || bits != 16 || rate == 0 || len(pcm) < 2 || len(pcm)%2 != 0 {
		return speechWave{}, fmt.Errorf("录音需为 16 位单声道 PCM WAV")
	}
	samples := make([]float32, len(pcm)/2)
	for i := range samples {
		samples[i] = float32(int16(binary.LittleEndian.Uint16(pcm[i*2:i*2+2]))) / 32768
	}
	return speechWave{sampleRate: int(rate), samples: samples}, nil
}
