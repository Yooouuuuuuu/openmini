package web

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestParseUsagePanelPage(t *testing.T) {
	// the 用量 page's two list items, as the panel's inner text joins them
	txt := "目前用量 info 已使用 6% 重設時間：下午6:40 每週上限 重設時間：11月5日下午12:40 已使用 1%"
	got := parseUsagePanel(txt)
	want := map[string]string{
		"current_used":   "6%",
		"current_resets": "下午6:40",
		"weekly_used":    "1%",
		"weekly_resets":  "11月5日下午12:40",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %q", k, got[k], v)
		}
	}
}

func TestModelsWithLevels(t *testing.T) {
	w := &Web{modelOptions: []string{"3.8 Flash", "3.1 Pro"}, levels: []string{"低", "中等", "高"}}
	want := []string{"3.8 Flash", "3.1 Pro", "3.8 Flash 低", "3.8 Flash 中等", "3.8 Flash 高", "3.1 Pro 低", "3.1 Pro 中等", "3.1 Pro 高"}
	if got := w.Models(); !reflect.DeepEqual(got, want) {
		t.Errorf("Models() = %v, want %v", got, want)
	}
	// a switch on top of a model gets no level variants
	w = &Web{modelOptions: []string{"3.1 Pro", "延伸思考"}, modeOptions: []string{"延伸思考"}, levels: []string{"高"}}
	if got := w.Models(); !reflect.DeepEqual(got, []string{"3.1 Pro", "延伸思考", "3.1 Pro 高"}) {
		t.Errorf("Models() with a switch = %v", got)
	}
}

func TestSplitLevel(t *testing.T) {
	w := &Web{levels: []string{"低", "中等", "高"}}
	cases := []struct{ in, model, level string }{
		{"3.1 Pro 高", "3.1 Pro", "高"},
		{"3.8 Flash 中等", "3.8 Flash", "中等"},
		{"3.1 Pro", "3.1 Pro", ""}, // plain: level left as it is
		{"高", "高", ""},             // a bare level is not a model plus level
	}
	for _, c := range cases {
		if m, l := w.splitLevel(c.in); m != c.model || l != c.level {
			t.Errorf("splitLevel(%q) = %q, %q; want %q, %q", c.in, m, l, c.model, c.level)
		}
	}
}

func TestEntryName(t *testing.T) {
	cases := []struct{ label, sub, want string }{
		{" 深入分析 ", "4 Neon", "4 Neon"}, // Dec 2026: description on top, model below
		{"全天候貼心協助", "4 Hydrogen", "4 Hydrogen"},
		{"3.1 Pro", "進階推論", "3.1 Pro"}, // Nov 2026: model on top
		{" 自動 ", "根據需求調整回覆", "自動"},     // Auto has no model name
		{"低", "快速高效", "低"},             // a thinking level
		{"延伸思考", "", "延伸思考"},           // an entry without a second line
	}
	for _, c := range cases {
		if got := entryName(c.label, c.sub); got != c.want {
			t.Errorf("entryName(%q, %q) = %q, want %q", c.label, c.sub, got, c.want)
		}
	}
}

func TestModelsPerModelLevels(t *testing.T) {
	w := &Web{modelOptions: []string{"自動", "4 Hydrogen", "4 Neon", "4 Carbonite"}, levels: []string{"低", "中等"}}
	w.noteLevels("自動", nil)                          // the submenu was hidden while 自動 was selected
	w.noteLevels("4 Neon", []string{"低", "中等", "高"}) // Neon offers 高, Hydrogen does not
	w.noteLevels("4 Hydrogen", []string{"低", "中等"})
	want := []string{"自動", "4 Hydrogen", "4 Neon", "4 Carbonite",
		"4 Hydrogen 低", "4 Hydrogen 中等",
		"4 Neon 低", "4 Neon 中等", "4 Neon 高",
		"4 Carbonite 低", "4 Carbonite 中等"} // not seen selected yet: the last list seen
	if got := w.Models(); !reflect.DeepEqual(got, want) {
		t.Errorf("Models() =\n %v\nwant\n %v", got, want)
	}
	// 高 is known from Neon even though the last list seen lacks it
	if m, l := w.splitLevel("4 Neon 高"); m != "4 Neon" || l != "高" {
		t.Errorf("splitLevel(4 Neon 高) = %q %q", m, l)
	}
	// a level not seen yet on a known picker model is split; the picker judges it
	if m, l := w.splitLevel("4 Carbonite 高"); m != "4 Carbonite" || l != "高" {
		t.Errorf("splitLevel(4 Carbonite 高) = %q %q", m, l)
	}
	// a level asked of a model without levels is still split, to be refused clearly
	if m, l := w.splitLevel("自動 高"); m != "自動" || l != "高" {
		t.Errorf("splitLevel(自動 高) = %q %q", m, l)
	}
}

func TestLevelsSurviveRestart(t *testing.T) {
	levelsFile = filepath.Join(t.TempDir(), "web-levels.json")
	w := &Web{modelOptions: []string{"自動", "4 Neon"}}
	w.noteLevels("4 Neon", []string{"低", "中等", "高"})
	w.noteLevels("自動", nil)
	// a new run whose picker was left on 自動: nothing seen yet in this run
	w2 := &Web{modelOptions: []string{"自動", "4 Neon"}}
	w2.loadLevels()
	want := []string{"自動", "4 Neon", "4 Neon 低", "4 Neon 中等", "4 Neon 高"}
	if got := w2.Models(); !reflect.DeepEqual(got, want) {
		t.Errorf("after a restart Models() = %v, want %v", got, want)
	}
}

// TestMain keeps the tests' saved levels out of the source tree.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "openmini-web-test")
	if err != nil {
		panic(err)
	}
	levelsFile = filepath.Join(dir, "web-levels.json")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
