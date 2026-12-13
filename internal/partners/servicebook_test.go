package partners

import (
	"fmt"
	"testing"
)

// B69.8 — a ticket a service issues is kept only when it is in the name of one of the travellers it was asked for and
// its file is what its type says; printed, it shows nothing of the file.
func TestB698_TicketsAreKeptOnlyForANamedTravellerAndOfTheirType(t *testing.T) {
	pdf := []byte("%PDF-1.4 admits Juno")
	got := cleanTickets([]ServiceTicket{
		{Traveller: 0, FileName: "seat 1.pdf", ContentType: "application/pdf", Data: pdf},
		{Traveller: 1, FileName: "nobody.pdf", ContentType: "application/pdf", Data: pdf},            // no second traveller
		{Traveller: 0, FileName: "fake.pdf", ContentType: "application/pdf", Data: []byte("<html>")}, // not a PDF
		{Traveller: 0, FileName: "a.exe", ContentType: "application/x-msdownload", Data: []byte("MZ")},
		{Traveller: 0, FileName: "../../x<script>.png", ContentType: "image/png", Data: []byte("\x89PNG\r\n\x1a\nrest")},
	}, 1)
	if len(got) != 2 || got[0].FileName != "seat 1.pdf" || got[1].FileName != "....xscript.png" {
		t.Fatalf("kept %v, want the PDF and the PNG, its name cleaned", got)
	}
	if s := fmt.Sprintf("%v %+v", got[0], got[0]); s != "[ticket seat 1.pdf application/pdf, 20 bytes] [ticket seat 1.pdf application/pdf, 20 bytes]" {
		t.Fatalf("a ticket printed as %q", s)
	}
}
