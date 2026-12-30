package imageargs

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestDeclaredArguments(t *testing.T) {
	for name, test := range map[string]struct{ dockerfile, global, later string }{
		"before and after FROM": {"# syntax=docker/dockerfile:1\nARG A=\nFROM ${A}x\nARG B\nARG A\n", "A", "B"},
		"Windows line ends":     {"\ufeffARG A=\r\n\r\nFROM x\r\nARG B=1\r\n", "A", "B"},
		"lower case and lists":  {"arg A=1 B=\"two words\" C\nfrom x\n", "A B C", ""},
		"continued":             {"ARG A=1 \\\n# note\n\n  B=2\nFROM x\nRUN a \\\n  ARG=1\n", "A B", ""},
		"backtick escape":       {"# escape=`\nARG A=C:\\\nARG B=1 `\n C=2\nFROM x\n", "A B C", ""},
		"comments":              {"# ARG A=1\nFROM x\n#ARG B\n", "", ""},
		"heredoc":               {"FROM x\nRUN <<EOF\nARG A\nend \\\nEOF\nARG B\n", "", "B"},
		"not a heredoc":         {"FROM x\nRUN echo $((1<<N))\nARG B\n", "", "B"},
	} {
		global, all := declared(test.dockerfile)
		maps.DeleteFunc(global, func(_ string, before bool) bool { return !before })
		maps.DeleteFunc(all, func(name string, _ bool) bool { return global[name] })
		join := func(names map[string]bool) string { return strings.Join(slices.Sorted(maps.Keys(names)), " ") }
		if join(global) != test.global || join(all) != test.later {
			t.Errorf("%s: before FROM %q, later %q; want %q and %q", name, join(global), join(all), test.global, test.later)
		}
	}
}

func TestOnlyDeclaredArgumentsAreGivenAndOnlyBuildArgsAreIdentity(t *testing.T) {
	settings := func(registry, index string) Settings {
		t.Helper()
		result, err := New(map[string]string{"BASE": registry, "UNUSED": "a.example"}, map[string]string{"INDEX": index, "OTHER": "x"})
		if err != nil {
			t.Fatal(err)
		}
		return result.For([]byte("ARG BASE=\nFROM ${BASE}debian\nARG INDEX\nARG UNUSED\n"))
	}
	first := settings("a.example/hub", "1")
	if want := map[string]string{"BASE": "a.example/hub/", "INDEX": "1"}; !maps.Equal(first.All(), want) {
		t.Fatalf("arguments = %v, want %v", first.All(), want)
	}
	if moved := settings("b.example:5000/hub/", "1"); moved.Identity("h") != first.Identity("h") || moved.All()["BASE"] != "b.example:5000/hub/" {
		t.Errorf("moving a registry changed the identity, or its address is wrong: %v", moved.All())
	}
	if settings("a.example/hub", "2").Identity("h") == first.Identity("h") {
		t.Error("another build argument keeps the identity")
	}
	if none := (Settings{Args: map[string]string{"INDEX": "1"}}).For([]byte("FROM x\n")); none.Identity("h") != "h" || none.String() != "" {
		t.Error("a Dockerfile that declares nothing got another identity")
	}
}

func TestSettingsAreChecked(t *testing.T) {
	for name, test := range map[string]struct {
		registries, args map[string]string
		want             string
	}{
		"scheme":        {map[string]string{"A": "https://r.example"}, nil, "without https://"},
		"no host":       {map[string]string{"A": "docker-hub"}, nil, "not a registry address"},
		"empty":         {map[string]string{"A": ""}, nil, "not a registry address"},
		"registry name": {map[string]string{"A-B": "r.example"}, nil, "not a valid argument name"},
		"arg name":      {nil, map[string]string{"A=B": "1"}, "not a valid argument name"},
		"two lines":     {nil, map[string]string{"A": "1\n2"}, "single line"},
		"in both":       {map[string]string{"A": "r.example"}, map[string]string{"A": "1"}, "in both"},
	} {
		if _, err := New(test.registries, test.args); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: err = %v, want %q", name, err, test.want)
		}
	}
	for _, registry := range []string{"localhost", "localhost:5000/x", "registry:5000", "r.example/a/b_c/"} {
		if _, err := New(map[string]string{"A": registry}, nil); err != nil {
			t.Errorf("%s: %v", registry, err)
		}
	}
}

func TestProxyIsGivenToEveryDockerfileAndIsNotIdentity(t *testing.T) {
	settings, err := New(nil, map[string]string{"INDEX": "1"})
	if err != nil {
		t.Fatal(err)
	}
	if settings, err = settings.WithProxy(Proxy{HTTPS: "http://p.example:3128", NoProxy: []string{"localhost", ".example"}}); err != nil {
		t.Fatal(err)
	}
	undeclared := settings.For([]byte("FROM x\n"))
	want := map[string]string{
		"HTTPS_PROXY": "http://p.example:3128", "https_proxy": "http://p.example:3128",
		"NO_PROXY": "localhost,.example", "no_proxy": "localhost,.example",
	}
	if !maps.Equal(undeclared.All(), want) {
		t.Errorf("arguments = %v, want %v", undeclared.All(), want)
	}
	if undeclared.Identity("h") != "h" {
		t.Error("a proxy changed the identity")
	}
	if want := "Proxy HTTPS_PROXY=http://p.example:3128\nProxy NO_PROXY=localhost,.example\n"; undeclared.String() != want {
		t.Errorf("log = %q, want %q", undeclared.String(), want)
	}
	if only := (Settings{Proxy: want}).For([]byte("FROM x\n")); !maps.Equal(only.All(), want) {
		t.Errorf("a proxy without other settings gave %v", only.All())
	}
}

func TestProxyIsChecked(t *testing.T) {
	for name, test := range map[string]struct {
		proxy Proxy
		want  string
	}{
		"no scheme":    {Proxy{HTTP: "p.example:3128"}, "images.proxy.http is not a proxy address"},
		"no host":      {Proxy{HTTPS: "http://:3128"}, "images.proxy.https is not a proxy address"},
		"password":     {Proxy{HTTP: "http://me:hunter2@p.example"}, "user name or password"},
		"bad password": {Proxy{HTTP: "http://me:hunter2%zz@p.example"}, "not a proxy address"},
		"joined hosts": {Proxy{NoProxy: []string{"a,b"}}, "not one host"},
		"in both":      {Proxy{HTTP: "http://p.example"}, "keep one"},
	} {
		settings := Settings{Args: map[string]string{"http_proxy": "x"}}
		_, err := settings.WithProxy(test.proxy)
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: err = %v, want %q", name, err, test.want)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: the error shows the password: %v", name, err)
		}
	}
}
