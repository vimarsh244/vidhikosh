package reader

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// cer is the character error rate: edits needed, over the length of the truth.
func cer(truth, got string) float64 {
	a, b := []rune(strings.Join(strings.Fields(truth), " ")), []rune(strings.Join(strings.Fields(got), " "))
	if len(a) == 0 {
		return 0
	}
	prev, cur := make([]int, len(b)+1), make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i, x := range a {
		cur[0] = i + 1
		for j, y := range b {
			d := prev[j]
			if x != y {
				d++
			}
			cur[j+1] = min(d, prev[j+1]+1, cur[j]+1)
		}
		prev, cur = cur, prev
	}
	return float64(prev[len(b)]) / float64(len(a))
}

// Real pages whose text is known, made to look scanned: 200 dpi, turned a
// little, blurred, greyed and noisy. Wide error rates mean the page pipeline
// got worse, not that Tesseract did.
func TestOCRErrorRate(t *testing.T) {
	need(t, "tesseract")
	for lang, most := range map[string]float64{"en": 0.02, "hi": 0.14} {
		t.Run(lang, func(t *testing.T) {
			if out, _ := exec.Command("tesseract", "--list-langs").CombinedOutput(); lang == "hi" && !strings.Contains(string(out), "hin") {
				t.Skip("Tesseract's Hindi data is not installed")
			}
			imgs, _ := filepath.Glob("testdata/ocr/" + lang + "*.jpg")
			if len(imgs) == 0 {
				t.Fatal("no pages")
			}
			sum := 0.0
			for _, img := range imgs {
				truth, err := os.ReadFile(strings.TrimSuffix(img, "jpg") + "txt")
				if err != nil {
					t.Fatal(err)
				}
				p, err := OCRImage(context.Background(), img, 1, lang == "hi")
				if err != nil {
					t.Fatal(err)
				}
				e := cer(string(truth), p.Text)
				sum += e
				t.Logf("%s  %.1f%% wrong, confidence %.2f", filepath.Base(img), e*100, p.Confidence)
			}
			if avg := sum / float64(len(imgs)); avg > most {
				t.Errorf("%.1f%% of characters wrong on average, the limit is %.0f%%", avg*100, most*100)
			} else {
				t.Logf("%.1f%% of characters wrong on average", avg*100)
			}
		})
	}
}
