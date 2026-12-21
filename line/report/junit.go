package report

import (
	"bytes"
	"encoding/xml"
	"time"
)

// ParseTestOutput extracts per-test results from a check log: `go test -json`
// events and JUnit XML documents, whichever the check's runners printed. JUnit
// is the common machine format of non-Go test runners (vitest --reporter=junit,
// node --test --test-reporter=junit, pytest --junitxml=-, cargo nextest, Gradle),
// so one parser serves every language line.
func ParseTestOutput(log []byte) []TestResult {
	return append(ParseGoTestJSON(log), ParseJUnitXML(log)...)
}

// ParseJUnitXML extracts the test cases of every <testsuites> or <testsuite>
// document embedded in a check log. Text around a document is ignored, and a
// document that is cut off yields the cases read before the cut. A case with a
// <failure> or <error> child failed, one with <skipped> was skipped, any other
// passed. Package is the case's classname, or the enclosing suite's name when
// the runner leaves classname empty.
func ParseJUnitXML(log []byte) []TestResult {
	var out []TestResult
	for rest := log; ; {
		start := nextJUnitRoot(rest)
		if start < 0 {
			return out
		}
		dec := xml.NewDecoder(bytes.NewReader(rest[start:]))
		dec.Strict = false
		cases, consumed := decodeJUnitCases(dec)
		out = append(out, cases...)
		rest = rest[start+max(consumed, 1):]
	}
}

func nextJUnitRoot(log []byte) int {
	a, b := bytes.Index(log, []byte("<testsuites")), bytes.Index(log, []byte("<testsuite"))
	if a >= 0 && (b < 0 || a <= b) {
		return a
	}
	return b
}

type junitCase struct {
	Classname string    `xml:"classname,attr"`
	Name      string    `xml:"name,attr"`
	Time      string    `xml:"time,attr"`
	Failure   *struct{} `xml:"failure"`
	Error     *struct{} `xml:"error"`
	Skipped   *struct{} `xml:"skipped"`
}

// decodeJUnitCases reads cases until the document's root element closes and
// returns them with the number of input bytes consumed.
func decodeJUnitCases(dec *xml.Decoder) ([]TestResult, int) {
	var out []TestResult
	var suites []string
	depth := 0
	for {
		tok, err := dec.Token()
		if err != nil {
			return out, int(dec.InputOffset())
		}
		switch el := tok.(type) {
		case xml.StartElement:
			depth++
			switch el.Name.Local {
			case "testsuite":
				name := ""
				for _, a := range el.Attr {
					if a.Name.Local == "name" {
						name = a.Value
					}
				}
				suites = append(suites, name)
			case "testcase":
				var c junitCase
				if dec.DecodeElement(&c, &el) != nil {
					return out, int(dec.InputOffset())
				}
				depth--
				out = append(out, c.result(suites))
			}
		case xml.EndElement:
			depth--
			if el.Name.Local == "testsuite" && len(suites) > 0 {
				suites = suites[:len(suites)-1]
			}
			if depth == 0 {
				return out, int(dec.InputOffset())
			}
		}
	}
}

func (c junitCase) result(suites []string) TestResult {
	pkg := c.Classname
	if pkg == "" && len(suites) > 0 {
		pkg = suites[len(suites)-1]
	}
	outcome := TestPassed
	switch {
	case c.Failure != nil || c.Error != nil:
		outcome = TestFailed
	case c.Skipped != nil:
		outcome = TestSkipped
	}
	var d time.Duration
	if secs, err := time.ParseDuration(c.Time + "s"); err == nil {
		d = secs
	}
	return TestResult{Package: pkg, Name: c.Name, Outcome: outcome, Duration: d}
}
