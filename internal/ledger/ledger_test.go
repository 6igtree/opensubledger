package ledger

import (
	"bytes"
	"errors"
	"testing"
)

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestCSV(t *testing.T) {
	entries := []Entry{{Date: "2027-01-01", Event: "e", Subject: "d", Party: "p", Reference: "a,b", Debit: "bank", Credit: "ar", Yen: 123}}
	var buf bytes.Buffer
	if err := WriteCSV(&buf, entries); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "date,event,subject,party,reference,debit,credit,amount_jpy\n2027-01-01,e,d,p,\"a,b\",bank,ar,123\n" {
		t.Fatal(buf.String())
	}
	if err := WriteCSV(brokenWriter{}, entries); err == nil {
		t.Fatal("lost write error")
	}
}
