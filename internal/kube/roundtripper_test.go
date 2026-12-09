/*
Copyright 2026 The Flux authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package kube

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	. "github.com/onsi/gomega"
)

func TestRetryingRoundTripperBoundsErrorBody(t *testing.T) {
	g := NewWithT(t)

	src := &countingReadCloser{rest: (1 << 20) + 64}
	rt := &retryingRoundTripper{wrapped: &staticRoundTripper{resp: &http.Response{
		StatusCode: http.StatusInternalServerError,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       src,
	}}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://apiserver.example/api", http.NoBody)
	g.Expect(err).NotTo(HaveOccurred())

	resp, err := rt.RoundTrip(req)
	g.Expect(src.read).To(BeNumerically("<=", (1<<20)+1))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
	got, err := io.ReadAll(resp.Body)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(len(got)).To(BeNumerically("<=", 1<<20))
	g.Expect(resp.Body.Close()).NotTo(HaveOccurred())
}

func TestRetryingRoundTripperRetriesTransientAPIError(t *testing.T) {
	g := NewWithT(t)

	wrapped := &jsonErrorRoundTripper{message: "etcdserver: leader changed"}
	rt := &retryingRoundTripper{wrapped: wrapped}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://apiserver.example/api", http.NoBody)
	g.Expect(err).NotTo(HaveOccurred())

	resp, err := rt.RoundTrip(req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
	g.Expect(wrapped.calls).To(Equal(2))
	g.Expect(resp.Body.Close()).NotTo(HaveOccurred())
}

func TestRetryingRoundTripperExactCapStillRetries(t *testing.T) {
	g := NewWithT(t)

	wrapped := &sizedJSONErrorRoundTripper{
		message: "etcdserver: leader changed",
		size:    maxAPIServerErrorBody,
	}
	rt := &retryingRoundTripper{wrapped: wrapped}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://apiserver.example/api", http.NoBody)
	g.Expect(err).NotTo(HaveOccurred())

	resp, err := rt.RoundTrip(req)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(resp.StatusCode).To(Equal(http.StatusInternalServerError))
	g.Expect(wrapped.calls).To(Equal(2))
	g.Expect(resp.Body.Close()).NotTo(HaveOccurred())
}

func TestRetryingRoundTripperInvalidJSON(t *testing.T) {
	g := NewWithT(t)

	rt := &retryingRoundTripper{wrapped: &staticRoundTripper{resp: &http.Response{
		StatusCode: http.StatusInternalServerError,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader([]byte("not-json"))),
	}}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://apiserver.example/api", http.NoBody)
	g.Expect(err).NotTo(HaveOccurred())

	_, err = rt.RoundTrip(req)
	g.Expect(err).To(HaveOccurred())
}

type countingReadCloser struct {
	rest int
	read int
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	if c.rest == 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > c.rest {
		n = c.rest
	}
	for i := 0; i < n; i++ {
		p[i] = 'a'
	}
	c.rest -= n
	c.read += n
	return n, nil
}

func (c *countingReadCloser) Close() error {
	return nil
}

type staticRoundTripper struct {
	resp *http.Response
}

func (s *staticRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return s.resp, nil
}

type jsonErrorRoundTripper struct {
	message string
	calls   int
}

func (j *jsonErrorRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	j.calls++
	payload, err := json.Marshal(kubernetesError{Message: j.message, Code: http.StatusInternalServerError})
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: http.StatusInternalServerError,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(payload)),
	}, nil
}

type sizedJSONErrorRoundTripper struct {
	message string
	size    int
	calls   int
}

func (s *sizedJSONErrorRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	s.calls++
	payload, err := json.Marshal(kubernetesError{Message: s.message, Code: http.StatusInternalServerError})
	if err != nil {
		return nil, err
	}
	if len(payload) > s.size {
		return nil, io.ErrShortBuffer
	}
	buf := bytes.Repeat([]byte{' '}, s.size)
	copy(buf, payload)
	return &http.Response{
		StatusCode: http.StatusInternalServerError,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(buf)),
	}, nil
}
