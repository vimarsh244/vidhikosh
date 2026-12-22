package library

import "testing"

func TestLawText(t *testing.T) {
	in := "Section 16\n\n*\n\nSection\r\n   16.\n&nbsp;\n\nEligibility and conditions\r\n  for taking input tax credit.-\n\n(1)\r\n Every registered person shall, in the manner specified in\n&nbsp;\n\nsection\r\n 49\n, be entitled to take credit.\n\n(2)\n&nbsp;\n\nNotwithstanding anything contained in this section, no person shall be entitled unless,-\n\n(a)\r\n he is in possession of such documents as may be\n&nbsp;\n\nprescribed\n;\n\n1\n[(aa)\r\n the details have been furnished under\n&nbsp;\n\nsection\r\n 37\n;]\n\n(b)\r\n he has received the goods."
	want := "(1) Every registered person shall, in the manner specified in section 49, be entitled to take credit.\n\n(2) Notwithstanding anything contained in this section, no person shall be entitled unless,-\n\n(a) he is in possession of such documents as may be prescribed;\n\n1 [(aa) the details have been furnished under section 37;]\n\n(b) he has received the goods."
	if got := LawText(in, "16", "Eligibility and conditions for taking input tax credit"); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	plain := "The text of a short section.\n\nIts second paragraph."
	if got := LawText(plain, "5", "Something else"); got != plain {
		t.Fatalf("plain text changed: %q", got)
	}
	if got := LawText("61. Scrutiny of returns.—(1) The proper officer may scrutinise.", "61", "Scrutiny of returns"); got != "(1) The proper officer may scrutinise." {
		t.Fatalf("heading kept: %q", got)
	}
}

func TestFirstSentence(t *testing.T) {
	text := "Extraordinary, Part-II, Section-3, Sub-section (ii)\nS.O. 1 (E). In exercise of the powers conferred by section 14 of the Customs Act, 1962 the Board makes the following amendments"
	got := shorten(firstSentence(text), 60)
	if got != "In exercise of the powers conferred by section 14 of the…" {
		t.Errorf("got %q", got)
	}
	if got := firstSentence("Subject: Clarification on refund of tax-reg.\n"); got != "Clarification on refund of tax" {
		t.Errorf("got %q", got)
	}
}
