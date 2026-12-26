package main

import (
	"fmt"
	"path/filepath"
	"testing"
)

// bigStore has five servers of 60 add-ons each and a few people, as the
// audit measured.
func bigStore(t testing.TB) *Store {
	st, err := openStore(filepath.Join(t.TempDir(), "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	st.update(func(s *Settings) {
		for i := 0; i < 5; i++ {
			c := &ServerConfig{ID: fmt.Sprint("s", i), Name: "Server", Addons: map[string]string{}}
			for j := 0; j < 60; j++ {
				c.Addons[fmt.Sprintf("plugin-%d-with-a-longish-name-1.2.3.jar", j)] = fmt.Sprint("project", j)
			}
			s.Servers = append(s.Servers, c)
		}
		for i := 0; i < 4; i++ {
			s.People = append(s.People, &User{ID: fmt.Sprint("u", i), Name: fmt.Sprint("Person", i), Role: roleAdmin, Servers: []string{"s1", "s3"}})
		}
	})
	return st
}

func BenchmarkServerLookup(b *testing.B) {
	st := bigStore(b)
	b.ReportAllocs()
	for b.Loop() {
		if st.server("s3") == nil {
			b.Fatal("missing")
		}
	}
}

func BenchmarkPersonLookup(b *testing.B) {
	st := bigStore(b)
	b.ReportAllocs()
	for b.Loop() {
		if st.person("u2") == nil {
			b.Fatal("missing")
		}
	}
}

// Callers change what they get back, so a lookup must hand out a copy.
func TestLookupsCantChangeTheStore(t *testing.T) {
	st := bigStore(t)
	s := st.server("s3")
	s.Name = "changed"
	s.Addons["plugin-0-with-a-longish-name-1.2.3.jar"] = "changed"
	u := st.person("u2")
	u.Name, u.Servers[0] = "changed", "changed"
	sftp := readSetting(st, func(s *Settings) *SFTPSettings { return &s.SFTP })
	sftp.On = true

	if s := st.server("s3"); s.Name != "Server" || s.Addons["plugin-0-with-a-longish-name-1.2.3.jar"] != "project0" {
		t.Errorf("a server lookup changed the store: %+v", s)
	}
	if u := st.person("u2"); u.Name != "Person2" || u.Servers[0] != "s1" {
		t.Errorf("a person lookup changed the store: %+v", u)
	}
	if st.view().SFTP.On {
		t.Error("readSetting handed out the store's own settings")
	}
	if st.server("nobody") != nil || st.person("nobody") != nil || st.count() != 4 {
		t.Error("lookups of nobody, or the count, are wrong")
	}
}
