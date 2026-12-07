package reqmap_test

import (
	"testing"

	"github.com/hemm-ems/hactl/internal/policy/reqmap"
	"github.com/hemm-ems/hactl/internal/policy/request"
)

// TestAnswerFilterNamesOnlyShownWriteAnswers — D-182: the answer to a
// service call is filtered for display; a read's answer, a write whose
// answer is not marked, and an unknown request get no answer filter here.
func TestAnswerFilterNamesOnlyShownWriteAnswers(t *testing.T) {
	cases := []struct {
		req  request.Request
		want reqmap.FilterKind
	}{
		{request.Request{Transport: request.REST, Method: "POST", Path: "/api/services/light/turn_on"}, reqmap.FilterServiceCall},
		{request.Request{Transport: request.REST, Method: "post", Path: "/api/services/script/x?return_response=true"}, reqmap.FilterServiceCall},
		{request.Request{Transport: request.REST, Method: "GET", Path: "/api/services"}, reqmap.FilterNone},
		{request.Request{Transport: request.REST, Method: "GET", Path: "/api/states/light.a"}, reqmap.FilterNone},
		{request.Request{Transport: request.REST, Method: "DELETE", Path: "/api/config/config_entries/entry/x"}, reqmap.FilterNone},
		{request.Request{Transport: request.REST, Method: "POST", Path: "/api/services/../states"}, reqmap.FilterNone},
		{request.Request{Transport: request.WS, Type: "call_service"}, reqmap.FilterNone},
	}
	for _, c := range cases {
		if got := reqmap.AnswerFilter(c.req).Kind; got != c.want {
			t.Errorf("%s %s %s%s: %q, want %q", c.req.Transport, c.req.Method, c.req.Path, c.req.Type, got, c.want)
		}
	}
}
