// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// upstreamOf returns the Upstream name that pins content as its descriptor
// set, or none for nil.
func upstreamOf(name string, content *v1alpha1.PinnedContent) *hub.Resource {
	u := &v1alpha1.Upstream{Spec: v1alpha1.UpstreamSpec{Protocol: v1alpha1.UpstreamProtocolGRPC}}
	if content != nil {
		u.Spec.GRPC = &v1alpha1.UpstreamGRPC{Descriptors: content}
	}
	return &hub.Resource{ID: hub.ID{Kind: v1alpha1.KindUpstream, Name: name}, Object: u}
}

// pinOf returns a pin of the file name, whose bytes are content.
func pinOf(name, content string) *v1alpha1.PinnedContent {
	return &v1alpha1.PinnedContent{File: name, Digest: revision.Sum([]byte(content)).String()}
}

// cached writes content into the artifact cache of the data directory data,
// under its digest, which cached returns.
func cached(t *testing.T, data, content string) string {
	t.Helper()
	d := revision.Sum([]byte(content))
	write(t, data, path.Join(nodedir.OCICacheDir, d.Hex()), content)
	return d.String()
}

// TestDescriptorPins checks that the sets of a Bundle are those of its
// Upstreams, in the order of their names, without the Upstreams that pin none.
func TestDescriptorPins(t *testing.T) {
	withoutSet := upstreamOf("b-without-a-set", nil)
	withoutSet.Object = &v1alpha1.Upstream{Spec: v1alpha1.UpstreamSpec{Protocol: v1alpha1.UpstreamProtocolHTTP, GRPC: &v1alpha1.UpstreamGRPC{}}}
	b := hub.NewBundle([]*hub.Resource{
		upstreamOf("z", pinOf("z.pb", "z")), upstreamOf("c", nil), withoutSet, upstreamOf("a", pinOf("a.pb", "a")),
		{ID: hub.ID{Kind: v1alpha1.KindRoute, Name: "m"}, Object: &v1alpha1.Route{}},
	})
	var got []string
	for _, pin := range descriptorPins(b) {
		got = append(got, pin.upstream+" "+pin.content.File)
	}
	if want := []string{"a a.pb", "z z.pb"}; !slices.Equal(got, want) {
		t.Errorf("the pinned sets are %q, want %q", got, want)
	}
}

// TestPinnedSets checks where the runner reads what an Upstream pins: a file
// from the Bundle's directory, or beside a Bundle of one file, and an image
// from the artifact cache of the ruralzd that serves the Bundle, each only
// when its bytes hash to the digest that the Bundle names.
func TestPinnedSets(t *testing.T) {
	const get = "/shop.cart.v1.CartService/GetCart"
	set := marshal(t, shopSet())
	dir, data := t.TempDir(), t.TempDir()
	write(t, dir, "pb/cart.binpb", set)
	write(t, dir, "note.txt", "no set")
	oneFile := write(t, dir, "ruralz.yaml", "")
	manifest := func(layers ...string) string {
		descs := make([]string, 0, len(layers))
		for _, l := range layers {
			descs = append(descs, `{"mediaType":"application/octet-stream","digest":"`+l+`","size":1}`)
		}
		return `{"schemaVersion":2,"config":{"digest":"sha256:0"},"layers":[` + strings.Join(descs, ",") + `]}`
	}
	image := func(digest string) *v1alpha1.PinnedContent {
		return &v1alpha1.PinnedContent{Image: "registry.shop.example/cart:1.2@" + digest}
	}
	layer := cached(t, data, set)
	const absent = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	altered := revision.Sum([]byte("another"))
	write(t, data, path.Join(nodedir.OCICacheDir, altered.Hex()), "altered")

	for _, tc := range []struct {
		name, bundle string
		content      *v1alpha1.PinnedContent
		want         string
	}{
		{"a file of a directory", dir, pinOf("pb/cart.binpb", set), ""},
		{"a file beside a Bundle of one file", oneFile, pinOf("pb/cart.binpb", set), ""},
		{"a file of another digest", dir, pinOf("pb/cart.binpb", "another"), "pb/cart.binpb does not hash to its digest"},
		{"a file that is absent", dir, pinOf("pb/none.binpb", set), "pb/none.binpb cannot be read: "},
		{"a directory", dir, pinOf("pb", set), "pb cannot be read: "},
		{
			"a file that holds no set", dir, pinOf("note.txt", "no set"),
			"note.txt: the content is no binary FileDescriptorSet: protoc --include_imports --descriptor_set_out=<file> writes one",
		},
		{"an image", dir, image(cached(t, data, manifest(layer))), ""},
		{"an image that ruralzd did not keep", dir, image(absent), "registry.shop.example/cart:1.2@" + absent + " is not in the artifact cache of ruralzd: cannot be read: "},
		{"an image without its layer", dir, image(cached(t, data, manifest(absent))), "@ is not in the artifact cache of ruralzd: cannot be read: "},
		{"an image that the cache holds altered", dir, image(altered.String()), "@ is not in the artifact cache of ruralzd: does not hash to its digest"},
		{"an image of two layers", dir, image(cached(t, data, manifest(layer, layer))), "@ is no image manifest with exactly one layer"},
		{"an image without a layer", dir, image(cached(t, data, manifest())), "@ is no image manifest with exactly one layer"},
		{"an image whose manifest is no JSON", dir, image(cached(t, data, "manifest")), "@ is no image manifest with exactly one layer"},
		{"an image whose layer has no digest", dir, image(cached(t, data, manifest("sha256:12"))), `@ names the digest "sha256:12", which is none`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := pinnedContent{bundle: tc.bundle, data: data}.sets(t.Context(), []descriptorPin{{upstream: "cart", content: tc.content}})
			if len(got) != 1 || got[0].upstream != "cart" {
				t.Fatalf("sets returned %d sets, want that of Upstream cart", len(got))
			}
			if tc.want == "" {
				if got[0].err != nil {
					t.Fatalf("the set failed: %v", got[0].err)
				}
				if _, ok := got[0].set.method(get); !ok {
					t.Errorf("the set has no method %s", get)
				}
				return
			}
			want := strings.Replace(tc.want, "@", tc.content.Image, 1)
			if strings.HasPrefix(tc.want, "registry") {
				want = tc.want
			}
			// Where the reason is the system's, its start says what cannot
			// be read.
			open := strings.HasSuffix(want, ": ")
			if err := got[0].err; err == nil || (!open && err.Error() != want) || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("the set failed with %v, want %q", err, want)
			}
		})
	}
}

// TestPinnedSetBehindALink checks that a set that a symbolic link names is
// read: the digest says what the content is.
func TestPinnedSetBehindALink(t *testing.T) {
	set := marshal(t, shopSet())
	dir := t.TempDir()
	outside := write(t, t.TempDir(), "cart.binpb", set)
	if err := os.Symlink(outside, filepath.Join(dir, "cart.binpb")); err != nil {
		t.Skipf("no symbolic link: %v", err)
	}
	got := pinnedContent{bundle: dir}.sets(t.Context(), []descriptorPin{{upstream: "cart", content: pinOf("cart.binpb", set)}})
	if got[0].err != nil {
		t.Errorf("the set failed: %v", got[0].err)
	}
}

// TestCallsTakeThePinnedSets checks which set describes the messages of a case
// without descriptors: the first one, by the names of the Upstreams, that has
// the method; and that a case whose method none of them has names those that
// could not be read.
func TestCallsTakeThePinnedSets(t *testing.T) {
	addr := serveShop(t, nil, answerShop)
	dir, bundle := t.TempDir(), t.TempDir()
	set := marshal(t, shopSet())
	write(t, bundle, "shop.pb", set)
	other := marshal(t, &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{{Name: new("empty.proto"), Syntax: new("proto3")}}})
	write(t, bundle, "other.pb", other)
	content := func(path, messages string) string {
		return caseFileOf("{name: c, protocol: grpc, request: {path: " + path + ", messages: " + messages + "}, expect: {grpcStatus: 0, messages: [{id: \"42\"}]}}")
	}
	const get = "/shop.cart.v1.CartService/GetCart"
	for _, tc := range []struct {
		name    string
		pins    []descriptorPin
		content string
		want    []string
	}{
		{
			"the first set that has the method",
			[]descriptorPin{{"a", pinOf("other.pb", other)}, {"b", pinOf("gone.pb", set)}, {"c", pinOf("shop.pb", set)}},
			content(get, `[{cartId: "42"}]`), nil,
		},
		{
			"no set has the method",
			[]descriptorPin{{"a", pinOf("other.pb", other)}, {"c", pinOf("shop.pb", set)}},
			content("/shop.cart.v1.CartService/DropCart", "[{}]"),
			[]string{"descriptors: no set that an Upstream of the Bundle pins has the method /shop.cart.v1.CartService/DropCart"},
		},
		{
			"a set that cannot be read",
			[]descriptorPin{{"a", pinOf("other.pb", other)}, {"cart", pinOf("shop.pb", "another")}, {"zoo", pinOf("other.pb", "another")}},
			content(get, `[{cartId: "42"}]`),
			[]string{"descriptors: no set that an Upstream of the Bundle pins has the method " + get +
				"; that of Upstream cart: shop.pb does not hash to its digest; that of Upstream zoo: other.pb does not hash to its digest"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tg := targetAt(t, "http://"+addr, still())
			tg.pinned = pinnedContent{bundle: bundle}.sets(t.Context(), tc.pins)
			check(t, failures(t, tg, dir, tc.content), tc.want...)
		})
	}
}

// TestListenersOfABundle checks which listener of a launched Bundle takes the
// cases: the first http one those without tls, the first https one those with
// it, and that a Bundle without one that a case needs runs no case.
func TestListenersOfABundle(t *testing.T) {
	const (
		plainCase    = "{name: a, request: {method: GET, path: /x}, expect: {status: 200}}"
		secureCase   = "{name: b, tls: {}, request: {method: GET, path: /x}, expect: {status: 200}}"
		device       = "{name: c, protocol: mqtt, request: {topic: a}}"
		secureDevice = "{name: d, protocol: mqtt, tls: {}, request: {topic: a}}"
		messageCase  = "{name: e, protocol: message, request: {topic: a}}"
	)
	at := func(protocol v1alpha1.ListenerProtocol, port int) launch.Listener {
		return launch.Listener{Port: launch.Port{Name: "l", Port: 1, TestPort: port}, Protocol: string(protocol)}
	}
	httpAt := func(port int) launch.Listener { return at(v1alpha1.ListenerProtocolHTTP, port) }
	httpsAt := func(port int) launch.Listener { return at(v1alpha1.ListenerProtocolHTTPS, port) }
	mqttAt := func(port int) launch.Listener { return at(v1alpha1.ListenerProtocolMQTT, port) }
	mqttsAt := func(port int) launch.Listener { return at(v1alpha1.ListenerProtocolMQTTS, port) }
	preview, released := milestone.Preview().Serves, func(milestone.Item) bool { return false }
	for _, tc := range []struct {
		name          string
		cases         []string
		listeners     []launch.Listener
		serves        func(milestone.Item) bool
		plain, secure string
		// want is the error, and mqtt and mqtts are where the devices connect.
		want        string
		mqtt, mqtts string
	}{
		{"cases without tls", []string{plainCase}, []launch.Listener{httpsAt(1), httpAt(2), httpAt(3)}, preview, "http://127.0.0.1:2", "", "", "", ""},
		{"cases with tls", []string{secureCase}, []launch.Listener{httpAt(2), httpsAt(3), httpsAt(4)}, preview, "", "https://127.0.0.1:3", "", "", ""},
		{"both", []string{plainCase, secureCase}, []launch.Listener{httpAt(2), httpsAt(3)}, preview, "http://127.0.0.1:2", "https://127.0.0.1:3", "", "", ""},
		{
			"listeners for devices first",
			[]string{plainCase, secureCase},
			[]launch.Listener{mqttAt(1), mqttsAt(2), httpAt(3), httpsAt(4)},
			preview, "http://127.0.0.1:3", "https://127.0.0.1:4",
			"", "", "",
		},
		{
			"listeners for devices alone",
			[]string{plainCase},
			[]launch.Listener{mqttAt(1), mqttsAt(2)},
			preview, "", "",
			"the Bundle has no http listener to send the cases without tls to", "", "",
		},
		{"devices without tls", []string{device}, []launch.Listener{httpAt(1), mqttsAt(2), mqttAt(3), mqttAt(4)}, preview, "", "", "", "mqtt://127.0.0.1:3", ""},
		{"devices with tls", []string{secureDevice}, []launch.Listener{httpsAt(1), mqttAt(2), mqttsAt(3), mqttsAt(4)}, preview, "", "", "", "", "mqtts://127.0.0.1:3"},
		{
			"cases of every kind",
			[]string{plainCase, device, secureDevice, secureCase, messageCase},
			[]launch.Listener{mqttAt(1), httpAt(2), httpsAt(3), mqttsAt(4)},
			preview, "http://127.0.0.1:2", "https://127.0.0.1:3",
			"", "mqtt://127.0.0.1:1", "mqtts://127.0.0.1:4",
		},
		{"messages of an event source, which need none", []string{messageCase}, nil, preview, "", "", "", "", ""},
		{"no mqtt listener", []string{device}, []launch.Listener{httpAt(1), mqttsAt(2)}, preview, "", "", "the Bundle has no mqtt listener to send the mqtt cases without tls to", "", ""},
		{"no mqtts listener", []string{secureDevice}, []launch.Listener{httpsAt(1), mqttAt(2)}, preview, "", "", "the Bundle has no mqtts listener to send the mqtt cases with tls to", "", ""},
		{"no http listener", []string{secureCase, plainCase}, []launch.Listener{httpsAt(3)}, preview, "", "", "the Bundle has no http listener to send the cases without tls to", "", ""},
		{
			"no http listener for a build without tls",
			[]string{plainCase},
			[]launch.Listener{httpsAt(3)},
			released, "", "",
			"the Bundle has no http listener to send the cases to; cases over TLS are Planned (M3: AI gateway)", "", "",
		},
		{"no https listener", []string{plainCase, secureCase}, []launch.Listener{httpAt(2)}, preview, "", "", "the Bundle has no https listener to send the cases with tls to", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at, err := listenersFor(load(t, t.TempDir(), caseFileOf(strings.Join(tc.cases, "\n  - "))), tc.listeners, tc.serves)
			if tc.want != "" {
				if err == nil || err.Error() != tc.want {
					t.Errorf("listenersFor failed with %v, want %q", err, tc.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var got [4]string
			for i, u := range []*url.URL{at.plain, at.secure, at.mqtt, at.mqtts} {
				if u != nil {
					got[i] = u.String()
				}
			}
			if want := [4]string{tc.plain, tc.secure, tc.mqtt, tc.mqtts}; got != want {
				t.Errorf("the cases go to %q, want %q", got, want)
			}
		})
	}
}

// TestSetsThatCasesNeed checks when a Bundle has to pin a descriptor set: for
// a case with messages and no descriptors, which is a problem at its request
// when no Upstream pins one.
func TestSetsThatCasesNeed(t *testing.T) {
	const undescribed = "{name: a, protocol: grpc, request: {path: /a.B/C, messages: [{}]}}"
	pinned := hub.NewBundle([]*hub.Resource{upstreamOf("cart", pinOf("cart.pb", "x"))})
	unpinned := hub.NewBundle([]*hub.Resource{upstreamOf("cart", nil)})
	for _, tc := range []struct {
		name, one string
		bundle    *hub.Bundle
		pins      int
		want      string
	}{
		{"messages without descriptors", undescribed, pinned, 1, ""},
		{"a Bundle that pins none", undescribed, unpinned, 0, "4:40: messages need descriptors: no Upstream of the Bundle pins a descriptor set\n"},
		{"messages with descriptors", "{name: a, protocol: grpc, request: {path: /a.B/C, descriptors: {file: x.pb}, messages: [{}]}}", unpinned, 0, ""},
		{"a call without messages", "{name: a, protocol: grpc, request: {path: /a.B/C}}", unpinned, 0, ""},
		{"another protocol", "{name: a, request: {method: GET, path: /x}, expect: {status: 200}}", unpinned, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			files := load(t, t.TempDir(), caseFileOf(tc.one))
			pins, err := pinsFor(files, tc.bundle, command.NewIO(&stderr, &stderr, nil, epoch, "linux"))
			if len(pins) != tc.pins || (err != nil) != (tc.want != "") {
				t.Errorf("pinsFor returned %d sets and %v, want %d", len(pins), err, tc.pins)
			}
			want := tc.want
			if want != "" {
				want = files[0].path + ":" + want
			}
			if stderr.String() != want {
				t.Errorf("standard error\n%q\nwant\n%q", stderr.String(), want)
			}
		})
	}
}

// TestCasesThatATargetCannotTake checks that --target refuses, before any case
// runs and with exit 2, each case with tls when it is no URL of TLS, each case
// with messages that nothing describes, each that speaks another protocol than
// the URL, and each message of an event source.
func TestCasesThatATargetCannotTake(t *testing.T) {
	const (
		device       = "{name: d, protocol: mqtt, request: {topic: a}}"
		secureDevice = "{name: e, tls: {}, protocol: mqtt, request: {topic: a}}"
		message      = "{name: f, protocol: message, request: {topic: a}}"
		secure       = "{name: a, tls: {}, request: {method: GET, path: /x}, expect: {status: 200}}"
		undescribed  = "{name: b, protocol: grpc, request: {path: /a.B/C, messages: [{}]}}"
		plain        = "{name: c, request: {method: GET, path: /x}, expect: {status: 200}}"
	)
	for _, tc := range []struct {
		name, scheme string
		cases        []string
		want         []string
	}{
		{"tls to an http target", "http", []string{plain, secure}, []string{"5:20: tls needs an https --target"}},
		{"messages without descriptors", "https", []string{undescribed, secure}, []string{"4:40: messages need descriptors with --target"}},
		{
			"both", "http",
			[]string{undescribed, plain, secure},
			[]string{"4:40: messages need descriptors with --target", "6:20: tls needs an https --target"},
		},
		{
			"devices to a web target", "https",
			[]string{device, plain, secureDevice},
			[]string{"4:25: protocol mqtt needs an mqtt or mqtts --target", "6:34: protocol mqtt needs an mqtt or mqtts --target"},
		},
		{
			"requests to a target for devices", "mqtts",
			[]string{secureDevice, plain, undescribed, secure},
			[]string{
				"5:5: protocol http needs an http or https --target",
				"6:25: protocol grpc needs an http or https --target",
				"7:5: protocol http needs an http or https --target",
			},
		},
		{"tls to an mqtt target", "mqtt", []string{device, secureDevice}, []string{"5:20: tls needs an mqtts --target"}},
		{
			"a message of an event source", "http",
			[]string{plain, message},
			[]string{"5:25: protocol message needs --bundle: no --target has an event source that takes its message"},
		},
		{
			"a message of an event source to a target for devices", "mqtt",
			[]string{device, message},
			[]string{"5:25: protocol message needs --bundle: no --target has an event source that takes its message"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := write(t, t.TempDir(), "a.yaml", caseFileOf(strings.Join(tc.cases, "\n  - ")))
			got := execute(t, "windows", "--target", tc.scheme+"://127.0.0.1:1", file)
			var want strings.Builder
			for _, line := range tc.want {
				_, _ = fmt.Fprintf(&want, "%s:%s\n", file, line)
			}
			if got.code != command.ExitNoResult || got.stdout != "" || got.stderr != want.String() {
				t.Errorf("exit %d, output %q, standard error\n%s\nwant exit 2 and\n%s", got.code, got.stdout, got.stderr, want.String())
			}
		})
	}
}
