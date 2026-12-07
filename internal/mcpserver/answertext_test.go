package mcpserver

import (
	"errors"
	"strings"
	"testing"
)

// TestAnswerTextSaysAFailureOnce — a --json failure prints its message inside
// the machine-class object (D-383); the `error:` line after it would say the
// same thing twice (#285 review). A failure whose output does not carry its
// message — prose, partial output, an object with another message — still
// gets the line.
func TestAnswerTextSaysAFailureOnce(t *testing.T) {
	err := errors.New("unknown flag: --bogus")
	obj := "{\n  \"ok\": false,\n  \"error\": \"usage\",\n  \"message\": \"unknown flag: --bogus\"\n}\n"
	if got := answerText(obj, err); got != obj {
		t.Errorf("answerText repeated the object's message:\n%s", got)
	}
	for _, out := range []string{
		"",
		"partial table\n",
		"{\n  \"ok\": false,\n  \"error\": \"usage\",\n  \"message\": \"something else\"\n}\n",
		"{\"healthy\": false}\n",
	} {
		if got := answerText(out, err); !strings.HasSuffix(got, "error: "+err.Error()) {
			t.Errorf("answerText(%q) lost the error line: %q", out, got)
		}
	}
}
