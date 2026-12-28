package wailsui

import (
	"strings"
	"unicode"

	"copywhere/internal/input"
)

// injectSpeechText 单列成变量便于测试预处理结果，生产实现注入到当前前台应用。
var injectSpeechText = input.InjectUnicodeText

// prepareSpeechText 在文本注入前做保守清洗：
//   - 去掉首尾空白，保留正文内部的换行、空格和标点；
//   - 识别结果只有标点/符号（如单独的“。”“。”“？”）时返回空串，不向其他应用注入。
func prepareSpeechText(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return text
		}
	}
	return ""
}
