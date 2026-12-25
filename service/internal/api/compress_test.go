package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"io"
	"strings"
	"testing"

	"github.com/521studios/encounter-builder-api/internal/auth"
	"github.com/aws/aws-lambda-go/events"
	chiproxy "github.com/awslabs/aws-lambda-go-api-proxy/chi"
)

// hm8b: answers go out gzipped to a client that takes it, in the form a Lambda Function
// URL needs (base64), so a long list of big encounters fits its 6 MB cap.
func TestAnswersAreGzippedThroughLambda(t *testing.T) {
	v, err := auth.NewVerifier(context.Background(), auth.Config{Issuer: "https://issuer.test", JWKSURL: "http://127.0.0.1:1/jwks"})
	if err != nil {
		t.Fatal(err)
	}
	st, lr := testDeps()
	lambda := chiproxy.NewV2(NewRouter(Config{Auth: v, Env: "test", Store: st, LetsRoll: lr}))
	get := func(headers map[string]string) events.APIGatewayV2HTTPResponse {
		req := events.APIGatewayV2HTTPRequest{RawPath: "/api/app/healthz", Headers: headers}
		req.RequestContext.HTTP.Method = "GET"
		res, err := lambda.ProxyWithContextV2(context.Background(), req)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("%v: %d %v", headers, res.StatusCode, err)
		}
		return res
	}

	plain := get(nil)
	if plain.IsBase64Encoded || !strings.HasPrefix(plain.Body, "{") {
		t.Fatalf("no Accept-Encoding: %+v", plain)
	}
	zipped := get(map[string]string{"accept-encoding": "gzip, deflate, br"})
	if !zipped.IsBase64Encoded {
		t.Fatalf("gzipped answer isn't base64: %+v", zipped)
	}
	raw, err := base64.StdEncoding.DecodeString(zipped.Body)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(zr); err != nil || string(b) != plain.Body {
		t.Fatalf("got %q, %v; want %q", b, err, plain.Body)
	}
}
