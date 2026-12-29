package llm

import (
	"context"
	"io"
	"net/http"
)

type streamActivityContextKey struct{}

func withStreamActivity(ctx context.Context, ping func()) context.Context {
	if ping == nil {
		return ctx
	}
	return context.WithValue(ctx, streamActivityContextKey{}, ping)
}

func streamActivityFromContext(ctx context.Context) func() {
	if ctx == nil {
		return nil
	}
	ping, _ := ctx.Value(streamActivityContextKey{}).(func())
	return ping
}

type streamActivityRoundTripper struct {
	base http.RoundTripper
}

func (t streamActivityRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	response, err := base.RoundTrip(request)
	if err != nil || response == nil || response.Body == nil {
		return response, err
	}
	ping := streamActivityFromContext(request.Context())
	if ping == nil {
		return response, nil
	}
	response.Body = &streamActivityBody{
		ReadCloser: response.Body,
		ping:       ping,
		lineStart:  true,
	}
	return response, nil
}

type streamActivityBody struct {
	io.ReadCloser
	ping      func()
	lineStart bool
}

func (b *streamActivityBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 && b.ping != nil {
		b.observe(p[:n])
	}
	return n, err
}

func (b *streamActivityBody) observe(data []byte) {
	for _, value := range data {
		if b.lineStart {
			switch value {
			case ':':
				b.ping()
				b.lineStart = false
			case '\r':
			case '\n':
			default:
				b.lineStart = false
			}
			continue
		}
		if value == '\n' {
			b.lineStart = true
		}
	}
}
