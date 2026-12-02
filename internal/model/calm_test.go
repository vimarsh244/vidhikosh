package model

import "testing"

func TestCalm(t *testing.T) {
	for in, want := range map[string]string{
		"M/S. P.I. POLYMERS VS. THE COMMERCIAL TAX OFFICER":                              "M/s. P.I. Polymers vs. the Commercial Tax Officer",
		"S/S RAJDHANI RICE MILL RICHA VS. THE COMMISSIONER, COMMERCIAL TAX U.P. LUCKNOW": "S/S Rajdhani Rice Mill Richa vs. the Commissioner, Commercial Tax U.P. Lucknow",
		"PRERNA SINGH Vs. COMMITTEE OF CREDITORS":                                        "Prerna Singh Vs. Committee of Creditors",
		"M/S BAGRI IMPEX PVT. LTD. VS. ASSISTANT COMMISSIONER OF INCOME TAX AND ORS":     "M/s Bagri Impex Pvt. Ltd. vs. Assistant Commissioner of Income Tax and Ors",
		"THE STATE TAX OFFICER (GST) VS. ABC LLP":                                        "The State Tax Officer (GST) vs. Abc LLP",
		"FORM GST RFD-01":                   "Form GST RFD-01",
		"Seeks to amend notification":       "Seeks to amend notification",
		"AUTOMATIC DATA PROCESSING 8471 41": "Automatic Data Processing 8471 41",
	} {
		if got := Calm(in); got != want {
			t.Errorf("Calm(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}
