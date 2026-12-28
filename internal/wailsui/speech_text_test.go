package wailsui

import "testing"

func TestPrepareSpeechText(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "正常文本仅去掉首尾空白", in: "  你好，世界。\n", want: "你好，世界。"},
		{name: "保留英文中的空格", in: "  hello world  ", want: "hello world"},
		{name: "单个句号", in: "。", want: ""},
		{name: "多个标点", in: "！？……，、", want: ""},
		{name: "纯符号和空白", in: " \t~—*+-=/\r\n", want: ""},
		{name: "纯空白", in: " \t\r\n\u3000", want: ""},
		{name: "空字符串", in: "", want: ""},
		{name: "小数中的标点保留", in: "3.14", want: "3.14"},
		{name: "单个数字属于有效内容", in: "1", want: "1"},
		{name: "带标点的英文保留", in: " OK! ", want: "OK!"},
		{name: "单个汉字属于有效内容", in: "中", want: "中"},
		{name: "句子中的标点保留", in: "a。", want: "a。"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := prepareSpeechText(tc.in); got != tc.want {
				t.Fatalf("prepareSpeechText(%q) = %q，期望 %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestTypeSpeechTextPreprocessesBeforeInjecting(t *testing.T) {
	s, _, _ := newTestService(t)
	s.mu.Lock()
	s.cfg.SpeechInput = true
	s.syncSpeechRuntimeLocked()
	s.mu.Unlock()

	orig := injectSpeechText
	t.Cleanup(func() { injectSpeechText = orig })
	var injected []string
	injectSpeechText = func(text string) { injected = append(injected, text) }

	for _, text := range []string{"。", "  ？！…  ", " \n~—  "} {
		if err := s.TypeSpeechText(text); err != nil {
			t.Fatalf("TypeSpeechText(%q): %v", text, err)
		}
	}
	if len(injected) != 0 {
		t.Fatalf("只有标点/符号的识别结果不应注入，实际注入: %q", injected)
	}

	if err := s.TypeSpeechText("  你好，世界。\n"); err != nil {
		t.Fatal(err)
	}
	if len(injected) != 1 || injected[0] != "你好，世界。" {
		t.Fatalf("有效文本应去掉首尾空白后注入，实际: %q", injected)
	}
}
