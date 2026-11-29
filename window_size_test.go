package main

import "testing"

func TestWindowSizePersistence(t *testing.T) {
	useTempDir(t)
	d := testStore(t)
	d.WindowSize = [2]int{960, 760}
	d.Topmost = true
	if err := saveData(d); err != nil {
		t.Fatal(err)
	}
	got, err := loadData()
	if err != nil {
		t.Fatal(err)
	}
	if got.WindowSize != d.WindowSize || !got.Topmost {
		t.Fatalf("窗口尺寸或其他设置未正确持久化：%+v", got)
	}
}

func TestNormalizeWindowSize(t *testing.T) {
	cases := []struct {
		name             string
		saved            [2]int
		screenW, screenH int
		wantW, wantH     int
	}{
		{"首次启动用默认尺寸", [2]int{}, 1920, 1080, winW, winH},
		{"恢复用户尺寸", [2]int{900, 760}, 1920, 1080, 900, 760},
		{"小于最小尺寸", [2]int{300, 200}, 1920, 1080, minWinW, minWinH},
		{"换小屏后限制到屏幕内", [2]int{2000, 1500}, 1280, 720, 1280, 720},
		{"屏幕尺寸未知只应用最小尺寸", [2]int{900, 760}, 0, 0, 900, 760},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, h := normalizeWindowSize(tc.saved, tc.screenW, tc.screenH)
			if w != tc.wantW || h != tc.wantH {
				t.Fatalf("normalizeWindowSize() = %dx%d，期望 %dx%d", w, h, tc.wantW, tc.wantH)
			}
		})
	}
}
