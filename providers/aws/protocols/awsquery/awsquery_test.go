package awsquery

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"pgregory.net/rapid"

	"github.com/jyotipmishra/nexusstack/providers/aws/awserr"
)

type tag struct {
	Key   string `query:"Key" xml:"Key,omitempty"`
	Value string `query:"Value" xml:"Value,omitempty"`
}

type inner struct {
	Arn string `query:"Arn" xml:"Arn,omitempty"`
}

type sample struct {
	Data     Blob       `query:"Data" xml:"Data,omitempty"`
	Counts   Map[int32] `query:"Counts" xml:"Counts,omitempty"`
	Labels   Map[tag]   `query:"Labels" xml:"Labels,omitempty"`
	Name     string     `query:"Name" xml:"Name,omitempty"`
	Count    *int32     `query:"Count" xml:"Count,omitempty"`
	Big      *int64     `query:"Big" xml:"Big,omitempty"`
	On       *bool      `query:"On" xml:"On,omitempty"`
	When     *time.Time `query:"When" xml:"When,omitempty"`
	Inner    *inner     `query:"Inner" xml:"Inner,omitempty"`
	Tags     []tag      `query:"Tags,list=member" xml:"Tags>member,omitempty"`
	Keys     []string   `query:"Keys,list=member" xml:"Keys>member,omitempty"`
	Flat     []string   `query:"Flat,flat" xml:"Flat,omitempty"`
	Untagged string
}

func (s *sample) Validate() error {
	if s.Name == "missing" {
		return awserr.MissingParameter("Name")
	}
	return nil
}

func ptr[T any](v T) *T { return &v }

func full() *sample {
	return &sample{
		Name: "n", Count: ptr(int32(-3)), Big: ptr(int64(1 << 40)), On: ptr(true),
		When:  ptr(time.Date(2026, 1, 2, 3, 4, 5, 600, time.UTC)),
		Inner: &inner{Arn: "arn:aws:iam::1:role/r"},
		Tags:  []tag{{Key: "a", Value: "1"}, {Key: "b", Value: "2"}},
		Keys:  []string{"x", "y"}, Flat: []string{"p", "q", "r"},
		Data: Blob("binary\x00data"), Counts: Map[int32]{"b": 2, "a": 1},
		Labels: Map[tag]{"k": {Key: "inner", Value: "v"}},
	}
}

func TestEncodeUsesAWSParameterNames(t *testing.T) {
	params, err := Encode(full())
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"Name": "n", "Count": "-3", "Big": "1099511627776", "On": "true", "When": "2026-01-02T03:04:05.0000006Z",
		"Inner.Arn": "arn:aws:iam::1:role/r", "Tags.member.1.Key": "a", "Tags.member.2.Value": "2",
		"Keys.member.2": "y", "Flat.3": "r", "Data": "YmluYXJ5AGRhdGE=",
		"Counts.entry.1.key": "a", "Counts.entry.1.value": "1", "Counts.entry.2.key": "b",
		"Labels.entry.1.value.Key": "inner",
	} {
		if got := params.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if _, ok := params["Untagged"]; ok {
		t.Error("an untagged field was encoded")
	}
}

func TestRoundTrip(t *testing.T) {
	for name, in := range map[string]*sample{"full": full(), "empty": {}} {
		params, err := Encode(in)
		if err != nil {
			t.Fatal(err)
		}
		out := &sample{}
		if err := Decode(params, out); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(in, out) {
			t.Errorf("%s: got %+v, want %+v", name, out, in)
		}
	}
}

func TestPropertyRoundTrip(t *testing.T) {
	text := rapid.StringMatching(`[ -~]{0,8}`)
	rapid.Check(t, func(rt *rapid.T) {
		in := &sample{Name: text.Draw(rt, "name")}
		if rapid.Bool().Draw(rt, "count") {
			in.Count = ptr(rapid.Int32().Draw(rt, "n"))
		}
		for range rapid.IntRange(0, 4).Draw(rt, "tags") {
			in.Tags = append(in.Tags, tag{Key: text.Draw(rt, "k"), Value: text.Draw(rt, "v")})
		}
		// An empty string is how a value is left out, so a tag with neither field set can't be
		// sent. AWS has the same limitation.
		for i := range in.Tags {
			if in.Tags[i].Key == "" && in.Tags[i].Value == "" {
				in.Tags[i].Key = "k"
			}
		}
		params, err := Encode(in)
		if err != nil {
			rt.Fatal(err)
		}
		out := &sample{}
		if err := Decode(params, out); err != nil {
			rt.Fatal(err)
		}
		if !reflect.DeepEqual(in, out) {
			rt.Fatalf("got %+v, want %+v", out, in)
		}
	})
}

func TestBlobAndMapXML(t *testing.T) {
	in := &sample{Data: Blob("hi"), Counts: Map[int32]{"b": 2, "a": 1}}
	raw, err := xml.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	want := `<Data>aGk=</Data><Counts><entry><key>a</key><value>1</value></entry><entry><key>b</key><value>2</value></entry></Counts>`
	if !strings.Contains(string(raw), want) {
		t.Fatalf("got %s", raw)
	}
	out := &sample{}
	if err := xml.Unmarshal(raw, out); err != nil || string(out.Data) != "hi" || out.Counts["b"] != 2 {
		t.Fatalf("%+v, %v", out, err)
	}
	if err := xml.Unmarshal([]byte(`<sample><Data>not base64!</Data></sample>`), &sample{}); err == nil {
		t.Fatal("bad base64 was accepted")
	}
	if err := xml.Unmarshal([]byte(`<sample><Counts><entry><key>a</key><value>x</value></entry></Counts></sample>`), &sample{}); err == nil {
		t.Fatal("a bad map value was accepted")
	}
	// Called directly: wrapping it in an anonymous struct fails earlier, for an unrelated reason.
	if err := (Map[chan int]{"k": nil}).MarshalXML(xml.NewEncoder(io.Discard), xml.StartElement{Name: xml.Name{Local: "M"}}); err == nil {
		t.Fatal("an unencodable map value should fail")
	}
	if err := (Map[int32]{}).MarshalXML(xml.NewEncoder(io.Discard), xml.StartElement{}); err == nil {
		t.Fatal("an element with no name should fail")
	}
}

func TestBlobAndMapParameters(t *testing.T) {
	for _, bad := range []url.Values{
		{"Data": {"not base64!"}},
		{"Counts.entry.1.key": {"a"}, "Counts.entry.1.value": {"x"}},
	} {
		if err := Decode(bad, &sample{}); err == nil {
			t.Errorf("%v was accepted", bad)
		}
	}
	params := url.Values{}
	for i := 1; i <= maxListItems+1; i++ {
		params.Set("Counts.entry."+strconv.Itoa(i)+".key", "k"+strconv.Itoa(i))
		params.Set("Counts.entry."+strconv.Itoa(i)+".value", "1")
	}
	if err := Decode(params, &sample{}); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("err = %v", err)
	}
	params.Del("Counts.entry." + strconv.Itoa(maxListItems+1) + ".key")
	exact := &sample{}
	if err := Decode(params, exact); err != nil || len(exact.Counts) != maxListItems {
		t.Fatalf("exactly at the limit: %d, %v", len(exact.Counts), err)
	}
	if _, err := Encode(&struct {
		M Map[float64] `query:"M"`
	}{M: Map[float64]{"k": 1}}); err == nil {
		t.Fatal("an unencodable map value should fail")
	}
}

func TestListsStopAtTheFirstGap(t *testing.T) {
	out := &sample{}
	err := Decode(url.Values{"Keys.member.1": {"a"}, "Keys.member.3": {"c"}}, out)
	if err != nil || !reflect.DeepEqual(out.Keys, []string{"a"}) {
		t.Fatalf("%v, %v", out.Keys, err)
	}
}

func TestListLengthIsLimited(t *testing.T) {
	params := url.Values{}
	for i := 1; i <= maxListItems+1; i++ {
		params.Set("Keys.member."+strconv.Itoa(i), "x")
	}
	if err := Decode(params, &sample{}); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("err = %v", err)
	}
	params.Del("Keys.member." + strconv.Itoa(maxListItems+1))
	out := &sample{}
	if err := Decode(params, out); err != nil || len(out.Keys) != maxListItems {
		t.Fatalf("exactly at the limit: %d, %v", len(out.Keys), err)
	}
}

func TestDecodeRejectsBadValues(t *testing.T) {
	for key, value := range map[string]string{
		"Count": "lots", "Big": "1.5", "On": "maybe", "When": "yesterday", "Inner.Arn": "", "Tags.member.1.Key": "",
	} {
		err := Decode(url.Values{key: {value}}, &sample{})
		if key == "Inner.Arn" || key == "Tags.member.1.Key" {
			if err != nil {
				t.Errorf("%s: an empty string is valid: %v", key, err)
			}
			continue
		}
		var e *awserr.Error
		if !errors.As(err, &e) || e.Type != "InvalidParameterValue" || !strings.Contains(e.Message, key) {
			t.Errorf("%s=%q: err = %v", key, value, err)
		}
	}
	if err := Decode(url.Values{"Count": {"2147483648"}}, &sample{}); err == nil {
		t.Error("an int32 overflow was accepted")
	}
}

type unsupported struct {
	Ratio *float64          `query:"Ratio"`
	Pairs map[string]string `query:"Pairs"`
}

func TestUnsupportedKindsAreErrors(t *testing.T) {
	if err := Decode(url.Values{"Ratio": {"1"}}, &unsupported{}); err == nil {
		t.Error("decoding a float should fail")
	}
	if _, err := Encode(unsupported{Ratio: ptr(1.0)}); err == nil {
		t.Error("encoding a float should fail")
	}
	if _, err := Encode(&struct {
		Items []float64 `query:"Items,flat"`
	}{Items: []float64{1}}); err == nil {
		t.Error("encoding a float list should fail")
	}
	if _, err := Encode(&struct {
		Inner struct {
			Ratio float64 `query:"Ratio"`
		} `query:"Inner"`
	}{}); err == nil {
		t.Error("encoding a nested float should fail")
	}
	if err := Decode(url.Values{"Items.1": {"1"}}, &struct {
		Items []float64 `query:"Items,flat"`
	}{}); err == nil {
		t.Error("decoding a float list should fail")
	}
	if err := Decode(url.Values{"Items.1.Bad": {"x"}}, &struct {
		Items []struct {
			Bad *int32 `query:"Bad"`
		} `query:"Items,flat"`
	}{}); err == nil {
		t.Error("an error inside a list item should be reported")
	}
	if err := Decode(url.Values{"Inner.Count": {"x"}}, &struct {
		Inner *struct {
			Count *int32 `query:"Count"`
		} `query:"Inner"`
	}{}); err == nil {
		t.Error("an error inside a nested struct should be reported")
	}
	if err := Decode(url.Values{"Inner.Count": {"x"}}, &struct {
		Inner struct {
			Count *int32 `query:"Count"`
		} `query:"Inner"`
	}{}); err == nil {
		t.Error("an error inside an embedded struct value should be reported")
	}
}

func TestPlainStructAndScalarFields(t *testing.T) {
	type value struct {
		Inner inner `query:"Inner"`
		N     int32 `query:"N"`
		B     bool  `query:"B"`
	}
	params, err := Encode(value{Inner: inner{Arn: "a"}, N: 7, B: true})
	if err != nil {
		t.Fatal(err)
	}
	var out value
	if err := Decode(params, &out); err != nil || out.Inner.Arn != "a" || out.N != 7 || !out.B {
		t.Fatalf("%+v, %v", out, err)
	}
}

func call(t *testing.T, method, body string, ops map[string]Operation) (*httptest.ResponseRecorder, string) {
	t.Helper()
	r := httptest.NewRequest(method, "/", strings.NewReader(body))
	w := httptest.NewRecorder()
	Serve(w, r, "2011-06-15", "https://example.test/doc/", ops)
	return w, w.Body.String()
}

func echo(_ context.Context, in *sample) (*sample, error) {
	if in.Name == "fail" {
		return nil, &awserr.Error{Type: "com.amazonaws.sts#ExpiredTokenException", QueryCode: "ExpiredTokenException", Status: 400, Message: "expired"}
	}
	if in.Name == "crash" {
		return nil, errors.New("secret internal detail")
	}
	return in, nil
}

var ops = map[string]Operation{"Echo": Op(echo)}

func TestServeSuccess(t *testing.T) {
	w, body := call(t, "POST", "Action=Echo&Version=2011-06-15&Name=hi&Tags.member.1.Key=a", ops)
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/xml" {
		t.Fatalf("%d %s", w.Code, body)
	}
	var got struct {
		XMLName xml.Name
		NS      string `xml:"xmlns,attr"`
		Result  sample `xml:"EchoResult"`
		Meta    struct {
			RequestID string `xml:"RequestId"`
		} `xml:"ResponseMetadata"`
	}
	if err := xml.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if got.XMLName.Local != "EchoResponse" || got.NS != "https://example.test/doc/" || got.Result.Name != "hi" || got.Result.Tags[0].Key != "a" || got.Meta.RequestID == "" {
		t.Fatalf("%+v\n%s", got, body)
	}
}

func TestServeErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		method, body, code string
		status             int
	}{
		"wrong method":   {"GET", "", "InvalidAction", 400},
		"bad form":       {"POST", "Action=%zz", "MalformedQueryString", 400},
		"unknown action": {"POST", "Action=Nope&Version=2011-06-15", "InvalidAction", 400},
		"no action":      {"POST", "Version=2011-06-15", "InvalidAction", 400},
		"wrong version":  {"POST", "Action=Echo&Version=2010-01-01", "InvalidParameterValue", 400},
		"bad value":      {"POST", "Action=Echo&Version=2011-06-15&Count=x", "InvalidParameterValue", 400},
		"validation":     {"POST", "Action=Echo&Version=2011-06-15&Name=missing", "MissingParameter", 400},
		"modeled error":  {"POST", "Action=Echo&Version=2011-06-15&Name=fail", "ExpiredTokenException", 400},
		"internal error": {"POST", "Action=Echo&Version=2011-06-15&Name=crash", "InternalFailure", 500},
	} {
		t.Run(name, func(t *testing.T) {
			w, body := call(t, tc.method, tc.body, ops)
			var got errorResponse
			if err := xml.Unmarshal([]byte(body), &got); err != nil {
				t.Fatalf("%v: %s", err, body)
			}
			if w.Code != tc.status || got.Error.Code != tc.code || got.RequestID == "" || got.Namespace == "" {
				t.Fatalf("%d %+v", w.Code, got)
			}
			wantFault := "Sender"
			if tc.status >= 500 {
				wantFault = "Receiver"
			}
			if got.Error.Type != wantFault {
				t.Fatalf("fault = %q", got.Error.Type)
			}
			if strings.Contains(body, "secret") {
				t.Fatalf("leaked an internal detail: %s", body)
			}
		})
	}
}

func TestServeLimitsParameterCount(t *testing.T) {
	var b strings.Builder
	b.WriteString("Action=Echo&Version=2011-06-15")
	for i := range maxParams {
		b.WriteString("&P" + strconv.Itoa(i) + "=x")
	}
	if w, _ := call(t, "POST", b.String(), ops); w.Code != 400 {
		t.Fatalf("status = %d", w.Code)
	}
}

func TestServeAcceptsExactlyTheParameterLimit(t *testing.T) {
	var b strings.Builder
	b.WriteString("Action=Echo&Version=2011-06-15")
	for i := range maxParams - 2 {
		b.WriteString("&P" + strconv.Itoa(i) + "=x")
	}
	if w, body := call(t, "POST", b.String(), ops); w.Code != 200 {
		t.Fatalf("status = %d: %s", w.Code, body)
	}
}

func TestServeReportsAnUnreadableBody(t *testing.T) {
	r := httptest.NewRequest("POST", "/", iotest.ErrReader(errors.New("too big")))
	w := httptest.NewRecorder()
	Serve(w, r, "v", "ns", ops)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d", w.Code)
	}
}

func FuzzServe(f *testing.F) {
	f.Add("Action=Echo&Version=2011-06-15&Name=hi&Tags.member.1.Key=a&Keys.member.1=x")
	f.Add("Action=Echo&Version=2011-06-15&Count=1&When=2026-01-02T03:04:05Z&Inner.Arn=a&Flat.1=f")
	f.Add("%zz")
	f.Fuzz(func(t *testing.T, body string) {
		w, out := call(t, "POST", body, ops)
		var anything struct{ XMLName xml.Name }
		if err := xml.Unmarshal([]byte(out), &anything); err != nil {
			t.Fatalf("response isn't XML: %q", out)
		}
		if w.Code >= 500 && !strings.Contains(body, "crash") {
			t.Fatalf("server error %d for %q", w.Code, body)
		}
	})
}
