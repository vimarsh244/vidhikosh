package reader

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestHindiDetection(t *testing.T) {
	o := Options{MinQuality: 55, Hindi: true}
	read := func(n string) Page {
		b, err := os.ReadFile("testdata/" + n)
		if err != nil {
			t.Fatal(err)
		}
		return judge(Page{N: 1, Text: Tidy(string(b))}, o)
	}
	if p := read("gazette-p3.txt"); !p.NeedsOCR || !p.HindiOnly || p.Method != "none" {
		t.Errorf("garbled Hindi page: %+v", p)
	}
	if p := read("gazette-p5.txt"); !p.NeedsOCR || !p.HindiOnly || p.Method != "text" || !strings.Contains(p.Text, "G.S.R. 968(E)") || strings.Contains(p.Text, "रािपत्र") {
		t.Errorf("mixed page: %+v", p)
	}
	if p := read("gazette-p6.txt"); p.NeedsOCR || p.Method != "text" {
		t.Errorf("English page: %+v", p)
	}
	good := "भारत सरकार वित्त मंत्रालय राजस्व विभाग अधिसूचना केन्द्रीय वस्तु एवं सेवा कर नियम, 2017 में और संशोधन करने के लिए निम्नलिखित नियम बनाती है, अर्थात् इन नियमों का संक्षिप्त नाम संशोधन नियम है ये राजपत्र में इनके प्रकाशन की तारीख को प्रवृत्त होंगे हृदय दुःख ज़रूरत पढ़ाई"
	if q := Assess(good); q.HindiBad || q.Score < 90 {
		t.Errorf("good Hindi: %+v", q)
	}
	if q := Assess("jftLVªh la- Mh,y—¼,u½ 04@0007@2003—26 xqqv zzkt brtv qwrtp"); q.Score > 40 {
		t.Errorf("legacy font text scored %v", q.Score)
	}
	if q := Assess("12,345.00 98,765.00 11.2% 2024-25 33 44 55 66 77 88 99 100 1,200 3,400 5,600 7,800 2023-24 1.0 2.0"); q.Score < 55 {
		t.Errorf("number table scored %v", q.Score)
	}
}

func need(t *testing.T, names ...string) {
	for _, n := range names {
		if _, err := exec.LookPath(n); err != nil {
			t.Skip(n + " is not installed")
		}
	}
}

func TestScannedPDF(t *testing.T) {
	need(t, "pdfinfo", "pdftotext", "pdftoppm", "tesseract")
	ctx := context.Background()
	pages, err := PDF(ctx, "testdata/scan.pdf", Options{MinQuality: 55})
	if err != nil || len(pages) != 1 || !pages[0].NeedsOCR || pages[0].HindiOnly {
		t.Fatalf("%+v %v", pages, err)
	}
	p, err := OCR(ctx, "testdata/scan.pdf", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"Directorate General of Foreign Trade", "Foreign Trade", "Chapter", "Notification No. 52"} {
		if !strings.Contains(p.Text, w) {
			t.Errorf("OCR text lacks %q", w)
		}
	}
	if p.Confidence < 0.85 || p.Quality < 80 || len(p.Words) < 150 {
		t.Errorf("confidence %.2f quality %.0f words %d", p.Confidence, p.Quality, len(p.Words))
	}
	for _, w := range p.Words {
		if w.B[0] < 0 || w.B[0]+w.B[2] > 1.01 || w.B[1]+w.B[3] > 1.01 {
			t.Fatalf("box outside the page: %+v", w)
		}
	}
}

func TestBadPDF(t *testing.T) {
	need(t, "pdfinfo")
	f := t.TempDir() + "/x.pdf"
	os.WriteFile(f, []byte("%PDF-1.4 nonsense"), 0o600)
	if _, err := PDF(context.Background(), f, Options{}); err == nil {
		t.Fatal("accepted a broken PDF")
	}
}

func TestHTML(t *testing.T) {
	p := HTML([]byte("<body><script>x</script><p>One <b>two</b></p><table><tr><td>A</td><td>B</td></tr></table></body>"))
	if len(p) != 1 || !strings.Contains(p[0].Text, "One two") || !strings.Contains(p[0].Text, "A B") || strings.Contains(p[0].Text, "x\n") {
		t.Fatalf("%q", p[0].Text)
	}
}

func TestTidy(t *testing.T) {
	for in, want := range map[string]string{
		"counsel has already\n\nSignature Not Verified\n\nfiled his note. The Revenue may file its note of\n\nDigitally signed by\nVISHAL ANAND\nDate: 2026.12.02\n17:02:47 IST\nReason:\n\nsubmissions within 3 days": "counsel has already\nfiled his note. The Revenue may file its note of\nsubmissions within 3 days",
		"Appeal admitted.\n\nSignature Not Verified\nDigitally signed by\nNISHA KHULBEY\nDate: 2026.12.02\n17:10:30 IST\nReason:\n\n3.\n\nTag with":                                                                    "Appeal admitted.\n\n3.\n\nTag with",
		"dated the 3rd August, 2001, namely:In the said": "dated the 3rd August, 2001, namely:\n\nIn the said",
		"has already\n\nSignature Not Verified\n\nDigitally signed by\nVISHAL ANAND\nDate: 2026.12.02\n17:02:47 IST\nReason:\n\nfiled his note": "has already\nfiled his note",
		"must be digitally signed by the supplier": "must be digitally signed by the supplier",
	} {
		got := Tidy(in)
		if got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
		if again := Tidy(got); again != got {
			t.Errorf("a second time gave %q", again)
		}
	}
}
