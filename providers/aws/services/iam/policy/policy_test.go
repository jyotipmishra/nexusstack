package policy

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

const s3Read = `{
  "Version": "2012-10-17",
  "Id": "example",
  "Statement": [{
    "Sid": "Read",
    "Effect": "Allow",
    "Action": ["s3:GetObject", "s3:List*"],
    "Resource": "arn:aws:s3:::bucket/*",
    "Condition": {"Bool": {"aws:SecureTransport": true}, "NumericLessThan": {"s3:max-keys": [10, "20"]}}
  }]
}`

const trust = `{"Version":"2012-10-17","Statement":{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com","AWS":["arn:aws:iam::1:root"]},"Action":"sts:AssumeRole"}}`

func TestParseIdentityPolicy(t *testing.T) {
	d, err := Parse(s3Read, Identity, MaxManaged)
	if err != nil {
		t.Fatal(err)
	}
	s := d.Statement[0]
	if d.Version != "2012-10-17" || s.Sid != "Read" || s.Effect != "Allow" {
		t.Fatalf("%+v", d)
	}
	if !reflect.DeepEqual(s.Action, []string{"s3:GetObject", "s3:List*"}) || !reflect.DeepEqual(s.Resource, []string{"arn:aws:s3:::bucket/*"}) {
		t.Fatalf("%+v", s)
	}
	if !reflect.DeepEqual(s.Condition["Bool"]["aws:SecureTransport"], []string{"true"}) || !reflect.DeepEqual(s.Condition["NumericLessThan"]["s3:max-keys"], []string{"10", "20"}) {
		t.Fatalf("%+v", s.Condition)
	}
}

func TestParseTrustPolicy(t *testing.T) {
	d, err := Parse(trust, Trust, MaxTrust)
	if err != nil {
		t.Fatal(err)
	}
	p := d.Statement[0].Principal
	if !reflect.DeepEqual(p["Service"], []string{"lambda.amazonaws.com"}) || !reflect.DeepEqual(p["AWS"], []string{"arn:aws:iam::1:root"}) {
		t.Fatalf("%+v", p)
	}
	d, err = Parse(`{"Statement":{"Effect":"Deny","NotPrincipal":"*","NotAction":"sts:*"}}`, Trust, MaxTrust)
	if err != nil || d.Statement[0].NotPrincipal["*"] != nil || len(d.Statement[0].NotPrincipal) != 1 {
		t.Fatalf("%+v, %v", d, err)
	}
}

func TestParseResourceBasedPolicy(t *testing.T) {
	doc := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"arn:aws:iam::111:role/app"},"Action":"dynamodb:GetItem","Resource":"arn:aws:dynamodb:us-east-1:111:table/orders"}]}`
	d, err := Parse(doc, ResourceBased, 20480)
	if err != nil || len(d.Statement) != 1 || d.Statement[0].Resource[0] != "arn:aws:dynamodb:us-east-1:111:table/orders" {
		t.Fatalf("got %+v, %v", d, err)
	}
}

func TestOlderVersionAndNotElements(t *testing.T) {
	if _, err := Parse(`{"Version":"2008-10-17","Statement":[{"Effect":"Deny","NotAction":"iam:*","NotResource":"*"}]}`, Identity, MaxManaged); err != nil {
		t.Fatal(err)
	}
}

func TestSizeLimitCountsWithoutWhitespace(t *testing.T) {
	doc := `{"Statement":{"Effect":"Allow","Action":"*","Resource":"*"}}`
	compact := len(doc)
	spaced := strings.ReplaceAll(doc, ",", ",     \n\t ")
	if _, err := Parse(spaced, Identity, compact); err != nil {
		t.Fatalf("whitespace counted against the limit: %v", err)
	}
	if _, err := Parse(doc, Identity, compact-1); err == nil || !strings.Contains(err.Error(), "over the limit") {
		t.Fatalf("err = %v", err)
	}
}

func TestRejectsMalformedDocuments(t *testing.T) {
	ok := `"Effect":"Allow","Action":"s3:GetObject","Resource":"*"`
	for name, tc := range map[string]struct {
		doc  string
		kind Kind
		want string
	}{
		"empty":                          {"  \n", Identity, "empty"},
		"not json":                       {"{", Identity, "single JSON object"},
		"two objects":                    {"{} {}", Identity, "single JSON object"},
		"array":                          {"[]", Identity, "single JSON object"},
		"no statements":                  {`{"Version":"2012-10-17"}`, Identity, "at least one statement"},
		"empty statement list":           {`{"Statement":[]}`, Identity, "at least one statement"},
		"bad version":                    {`{"Version":"2020-01-01","Statement":{` + ok + `}}`, Identity, "Version must be"},
		"version wrong type":             {`{"Version":1,"Statement":{` + ok + `}}`, Identity, "Version has the wrong type"},
		"id wrong type":                  {`{"Id":1,"Statement":{` + ok + `}}`, Identity, "Id has the wrong type"},
		"unknown top level":              {`{"Extra":1,"Statement":{` + ok + `}}`, Identity, `unknown element "Extra"`},
		"statement wrong type":           {`{"Statement":"x"}`, Identity, "Statement has the wrong type"},
		"statement not object":           {`{"Statement":["x"]}`, Identity, "must be an object"},
		"bad effect":                     {`{"Statement":{"Effect":"Maybe","Action":"*","Resource":"*"}}`, Identity, "Effect must be"},
		"effect wrong type":              {`{"Statement":{"Effect":1,"Action":"*","Resource":"*"}}`, Identity, "Effect has the wrong type"},
		"sid wrong type":                 {`{"Statement":{"Sid":1,` + ok + `}}`, Identity, "Sid has the wrong type"},
		"no action":                      {`{"Statement":{"Effect":"Allow","Resource":"*"}}`, Identity, "exactly one of Action"},
		"both actions":                   {`{"Statement":{"Effect":"Allow","Action":"*","NotAction":"*","Resource":"*"}}`, Identity, "exactly one of Action"},
		"bad action":                     {`{"Statement":{"Effect":"Allow","Action":"GetObject","Resource":"*"}}`, Identity, "isn't a valid action"},
		"empty action list":              {`{"Statement":{"Effect":"Allow","Action":[],"Resource":"*"}}`, Identity, "must not be empty"},
		"action wrong type":              {`{"Statement":{"Effect":"Allow","Action":1,"Resource":"*"}}`, Identity, "Action has the wrong type"},
		"no resource":                    {`{"Statement":{"Effect":"Allow","Action":"*"}}`, Identity, "needs a Resource"},
		"both resources":                 {`{"Statement":{"Effect":"Allow","Action":"*","Resource":"*","NotResource":"*"}}`, Identity, "both Resource and NotResource"},
		"principal in identity":          {`{"Statement":{` + ok + `,"Principal":"*"}}`, Identity, "can't name a Principal"},
		"unknown element":                {`{"Statement":{` + ok + `,"Extra":1}}`, Identity, `unknown element "Extra"`},
		"resource-based needs principal": {`{"Statement":{"Effect":"Allow","Action":"dynamodb:GetItem","Resource":"*"}}`, ResourceBased, "resource-based policy statement needs a Principal"},
		"resource-based needs resource":  {`{"Statement":{"Effect":"Allow","Principal":"*","Action":"dynamodb:GetItem"}}`, ResourceBased, "needs a Resource or NotResource"},
		"trust needs principal":          {`{"Statement":{"Effect":"Allow","Action":"sts:AssumeRole"}}`, Trust, "needs a Principal"},
		"both principals":                {`{"Statement":{"Effect":"Allow","Action":"sts:AssumeRole","Principal":"*","NotPrincipal":"*"}}`, Trust, "both Principal and NotPrincipal"},
		"principal not star":             {`{"Statement":{"Effect":"Allow","Action":"sts:AssumeRole","Principal":"everyone"}}`, Trust, `must be "*"`},
		"unknown principal type":         {`{"Statement":{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Robot":"x"}}}`, Trust, "unknown principal type"},
		"principal wrong type":           {`{"Statement":{"Effect":"Allow","Action":"sts:AssumeRole","Principal":1}}`, Trust, "Principal has the wrong type"},
		"principal value type":           {`{"Statement":{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"AWS":1}}}`, Trust, "Principal has the wrong type"},
		"not principal type":             {`{"Statement":{"Effect":"Allow","Action":"sts:AssumeRole","NotPrincipal":1}}`, Trust, "NotPrincipal has the wrong type"},
		"condition wrong type":           {`{"Statement":{` + ok + `,"Condition":"x"}}`, Identity, "Condition has the wrong type"},
		"condition value type":           {`{"Statement":{` + ok + `,"Condition":{"Null":{"k":{"a":1}}}}}`, Identity, "condition value must be"},
		"condition list item":            {`{"Statement":{` + ok + `,"Condition":{"Null":{"k":[null]}}}}`, Identity, "condition value must be"},
		"not resource type":              {`{"Statement":{"Effect":"Allow","Action":"*","NotResource":1}}`, Identity, "NotResource has the wrong type"},
		"not action type":                {`{"Statement":{"Effect":"Allow","NotAction":1,"Resource":"*"}}`, Identity, "NotAction has the wrong type"},
		"resource type":                  {`{"Statement":{"Effect":"Allow","Action":"*","Resource":1}}`, Identity, "Resource has the wrong type"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(tc.doc, tc.kind, MaxInline)
			var e *Error
			if !errors.As(err, &e) || !strings.Contains(e.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestStatementNumberIsReported(t *testing.T) {
	_, err := Parse(`{"Statement":[{"Effect":"Allow","Action":"*","Resource":"*"},{"Effect":"Nope","Action":"*","Resource":"*"}]}`, Identity, MaxInline)
	if err == nil || !strings.HasPrefix(err.Error(), "Statement 2:") {
		t.Fatalf("err = %v", err)
	}
}

func FuzzParse(f *testing.F) {
	f.Add(s3Read)
	f.Add(trust)
	f.Add(`{"Statement":{"Effect":"Allow","Action":"*","Resource":"*","Condition":{"Null":{"k":[1,true,"x"]}}}}`)
	f.Fuzz(func(t *testing.T, doc string) {
		for _, kind := range []Kind{Identity, Trust} {
			d, err := Parse(doc, kind, MaxInline)
			if err == nil && len(d.Statement) == 0 {
				t.Fatalf("accepted a document with no statements: %q", doc)
			}
			if err != nil {
				var e *Error
				if !errors.As(err, &e) {
					t.Fatalf("an error that isn't a policy error: %v", err)
				}
			}
		}
	})
}
