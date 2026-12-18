package platform

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
)

func TestCFHTMLRoundTrip(t *testing.T) {
	for _, fragment := range []string{"", "<b>hello</b>", "<p>漢字 ✓ 🙂</p>\r\n", "StartFragment:0000000000\n<b>x</b>"} {
		t.Run(fragment, func(t *testing.T) {
			b, err := winWrapCFHTML(fragment)
			if err != nil {
				t.Fatal(err)
			}
			got, err := winParseCFHTML(b)
			if err != nil || got != fragment {
				t.Fatalf("got %q, %v", got, err)
			}
			var startHTML, endHTML, startFragment, endFragment int
			_, err = fmt.Sscanf(string(b), "Version:1.0\r\nStartHTML:%d\r\nEndHTML:%d\r\nStartFragment:%d\r\nEndFragment:%d\r\n", &startHTML, &endHTML, &startFragment, &endFragment)
			if err != nil {
				t.Fatal(err)
			}
			if string(b[startFragment:endFragment]) != fragment || string(b[startHTML:startHTML+6]) != "<html>" || endHTML != len(b)-1 || b[endHTML] != 0 {
				t.Fatal("incorrect byte offsets or terminating NUL")
			}
		})
	}
}

func TestCFHTMLMalformed(t *testing.T) {
	b, _ := winWrapCFHTML("<p>é</p>")
	for _, bad := range [][]byte{
		nil, []byte("<html>no header</html>"), b[:80],
		bytes.Replace(b, []byte("StartFragment:"), []byte("StartFragment:-"), 1),
		bytes.Replace(b, []byte("EndFragment:"), []byte("EndFragment:9999999999"), 1),
		bytes.Replace(b, []byte("StartHTML:"), []byte("StartHTML:9999999999"), 1),
		bytes.Replace(b, []byte("EndHTML:"), []byte("EndHTML:0000000001"), 1),
		bytes.Replace(b, []byte("é"), []byte{0xc0, 0xaf}, 1),
		bytes.Replace(b, []byte("<p>"), []byte{0, 0, 0}, 1),
	} {
		if _, err := winParseCFHTML(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	for _, bad := range []string{"a\x00b", string([]byte{0xff})} {
		if _, err := winWrapCFHTML(bad); err == nil {
			t.Fatal("accepted bad HTML")
		}
	}
	// -1 context offsets are valid: fragments remain absolute byte offsets.
	withoutContext := bytes.Replace(bytes.Replace(b, []byte("StartHTML:0000000105"), []byte("StartHTML:-000000001"), 1), []byte(fmt.Sprintf("EndHTML:%010d", len(b)-1)), []byte("EndHTML:-000000001"), 1)
	if got, err := winParseCFHTML(withoutContext); err != nil || got != "<p>é</p>" {
		t.Fatalf("no context: %q %v", got, err)
	}
}

func TestCFHTMLHeaderLineEndings(t *testing.T) {
	for _, ending := range []string{"\r", "\n", "\r\n"} {
		const fragment = "text: with a colon\nand UTF-8 é"
		const fields = "Version:1.0|StartHTML:-1|EndHTML:-1|StartFragment:%010d|EndFragment:%010d|"
		header := strings.ReplaceAll(fields, "|", ending)
		start := len(fmt.Sprintf(header, 0, 0))
		b := []byte(fmt.Sprintf(header, start, start+len(fragment)) + fragment)
		got, err := winParseCFHTML(b)
		if err != nil || got != fragment {
			t.Fatalf("ending %q: %q %v", ending, got, err)
		}
	}
}

func TestDropFilesRoundTrip(t *testing.T) {
	for _, paths := range [][]string{nil, {`C:\bundle\one.txt`}, {`C:\漢字\🙂.txt`, `\\server\share\folder`, `C:\folder\two.txt`}} {
		b, err := winEncodeDropFiles(paths)
		if err != nil {
			t.Fatal(err)
		}
		if binary.LittleEndian.Uint32(b) != 20 || binary.LittleEndian.Uint32(b[16:]) != 1 || !bytes.Equal(b[len(b)-4:], []byte{0, 0, 0, 0}) {
			t.Fatal("wrong DROPFILES layout")
		}
		got, err := winDecodeDropFiles(b)
		if err != nil || strings.Join(got, "|") != strings.Join(paths, "|") {
			t.Fatalf("%q != %q: %v", got, paths, err)
		}
		// POINT and fNC are irrelevant to file enumeration.
		binary.LittleEndian.PutUint32(b[4:], 0xffffffff)
		binary.LittleEndian.PutUint32(b[12:], 1)
		if _, err := winDecodeDropFiles(b); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDropFilesMalformed(t *testing.T) {
	b, _ := winEncodeDropFiles([]string{`C:\test`})
	for _, n := range []int{0, 1, 19, 20, 21, len(b) - 1, len(b) - 2} {
		if _, err := winDecodeDropFiles(b[:n]); err == nil {
			t.Fatalf("accepted truncated list at %d", n)
		}
	}
	for _, off := range []uint32{0, 19, 21, 0xffffffff} {
		bad := bytes.Clone(b)
		binary.LittleEndian.PutUint32(bad, off)
		if _, err := winDecodeDropFiles(bad); err == nil {
			t.Fatalf("accepted offset %d", off)
		}
	}
	bad := bytes.Clone(b)
	binary.LittleEndian.PutUint32(bad[16:], 0)
	if _, err := winDecodeDropFiles(bad); err == nil {
		t.Fatal("accepted ANSI as Unicode")
	}
	for _, path := range []string{"", "foo\x00bar", string([]byte{0xff}), strings.Repeat("x", 32768)} {
		if _, err := winEncodeDropFiles([]string{path}); err == nil {
			t.Fatal("accepted invalid path")
		}
	}
}

func TestDropFilesANSIValidation(t *testing.T) {
	b := make([]byte, 20)
	binary.LittleEndian.PutUint32(b, 20)
	b = append(b, []byte("C:\\one\x00C:\\two\x00\x00")...)
	if count, wide, err := winValidateDropFiles(b); err != nil || wide || count != 2 {
		t.Fatalf("ANSI list: %d %v %v", count, wide, err)
	}
	if _, _, err := winValidateDropFiles(b[:len(b)-1]); err == nil {
		t.Fatal("accepted unterminated ANSI list")
	}
}

func FuzzWinClipboardFormats(f *testing.F) {
	b, _ := winWrapCFHTML("<b>é</b>")
	drop, _ := winEncodeDropFiles([]string{`C:\foo`})
	f.Add(b)
	f.Add(drop)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _ = winParseCFHTML(b)
		_, _ = winDecodeDropFiles(b)
		_, _, _ = winValidateDropFiles(b)
	})
}
