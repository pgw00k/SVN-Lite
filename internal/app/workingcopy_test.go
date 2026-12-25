package app

import (
	"encoding/xml"
	"testing"
)

func TestParseRevision(t *testing.T) {
	if got, err := parseRevision("123"); err != nil || got != 123 {
		t.Fatalf("parseRevision = %d, %v", got, err)
	}
	for _, bad := range []string{"", "-1", "abc"} {
		if _, err := parseRevision(bad); err == nil {
			t.Errorf("parseRevision(%q) expected error", bad)
		}
	}
}

func TestWorkingCopyStatusDetectsDirtyEntries(t *testing.T) {
	data := []byte(`<status><target path="."><entry path="changed.txt"><wc-status item="modified" props="none"/></entry></target></status>`)
	var s workingCopyStatusXML
	if err := xml.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	if len(s.Targets) != 1 || len(s.Targets[0].Entries) != 1 {
		t.Fatalf("unexpected status parse: %#v", s)
	}
	if s.Targets[0].Entries[0].WCStatus.Item != "modified" {
		t.Fatalf("unexpected status item: %#v", s.Targets[0].Entries[0])
	}
}

func TestWorkingCopyInfoXML(t *testing.T) {
	data := []byte(`<info><entry kind="dir" path="." revision="77"><url>https://example.test/svn/trunk</url><wc-info><wcroot-abspath>/tmp/wc</wcroot-abspath></wc-info></entry></info>`)
	var x workingCopyInfoXML
	if err := xml.Unmarshal(data, &x); err != nil {
		t.Fatal(err)
	}
	if len(x.Entries) != 1 || x.Entries[0].URL != "https://example.test/svn/trunk" || x.Entries[0].WCInfo.Root != "/tmp/wc" {
		t.Fatalf("unexpected info parse: %#v", x)
	}
}
