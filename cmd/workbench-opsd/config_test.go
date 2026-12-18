package main

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

func goodConfigJSON() string {
	return `{
 "control_socket":"/run/workbench-opsd/control.sock","admin_socket":"/run/workbench-opsd/admin.sock",
 "control_peer_uid":1001,"web_listen":"unix:/run/workbench-opsd-web/web.sock",
 "rp_id":"ops.workbench.example.test","origin":"https://ops.workbench.example.test",
 "run_as":{"kit":{"user":"kit","uid":1000,"gid":1000,"extra_groups":["docker"]},"root":{"user":"root","uid":0,"gid":0,"extra_groups":[]}},
 "deny_cwd_owner_uids":[1001],"deny_cwd_prefixes":["/home/user","/tmp"],
 "proposal_ttl":"10m","confirm_window":"120s","max_pending":8,"max_running":2,"max_proposals_per_hour":20}`
}

func TestLoadConfig(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	os.WriteFile(p, []byte(goodConfigJSON()), 0o600)
	c, _, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.proposalTTL.Minutes() != 10 || c.confirmWindow.Seconds() != 120 || c.MaxPending != 8 {
		t.Fatalf("%+v", c)
	}
	for name, mut := range map[string]func(string) string{
		"unknown field": func(s string) string { return strings.Replace(s, `"max_running":2`, `"max_running":2,"bogus":1`, 1) },
		"http origin":   func(s string) string { return strings.Replace(s, `"origin":"https://`, `"origin":"http://`, 1) },
		"rp mismatch": func(s string) string {
			return strings.Replace(s, `"rp_id":"ops.workbench.example.test"`, `"rp_id":"workbench.example.test"`, 1)
		},
		"root not 0": func(s string) string {
			return strings.Replace(s, `"root":{"user":"root","uid":0`, `"root":{"user":"root","uid":5`, 1)
		},
		"bad ttl": func(s string) string { return strings.Replace(s, `"10m"`, `"soon"`, 1) },
		"lan tcp": func(s string) string {
			return strings.Replace(s, `unix:/run/workbench-opsd-web/web.sock`, `tcp:0.0.0.0:844`, 1)
		},
		"agent peer 0": func(s string) string { return strings.Replace(s, `"control_peer_uid":1001`, `"control_peer_uid":0`, 1) },
	} {
		os.WriteFile(p, []byte(mut(goodConfigJSON())), 0o600)
		if _, _, err := LoadConfig(p); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	os.WriteFile(p, []byte(strings.Replace(goodConfigJSON(), `unix:/run/workbench-opsd-web/web.sock`, `tcp:127.0.0.1:844`, 1)), 0o600)
	if _, _, err := LoadConfig(p); err != nil {
		t.Fatalf("loopback tcp refused: %v", err)
	}
}

func fakeLookup(uid, gid, home string, groups map[string]string) userLookup {
	return userLookup{
		userByName: func(n string) (*user.User, error) {
			if n == "kit" {
				return &user.User{Username: "kit", Uid: uid, Gid: gid, HomeDir: home}, nil
			}
			if n == "root" {
				return &user.User{Username: "root", Uid: "0", Gid: "0", HomeDir: "/root"}, nil
			}
			return nil, errors.New("no such user")
		},
		groupByName: func(n string) (*user.Group, error) {
			if g, ok := groups[n]; ok {
				return &user.Group{Name: n, Gid: g}, nil
			}
			return nil, errors.New("no such group")
		},
		groupByID: func(id string) (*user.Group, error) {
			if id == "0" {
				return &user.Group{Name: "root", Gid: "0"}, nil
			}
			return &user.Group{Name: "kit", Gid: id}, nil
		},
	}
}

func TestPinIdentities(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.json")
	os.WriteFile(p, []byte(goodConfigJSON()), 0o600)
	c, _, _ := LoadConfig(p)
	ids, err := PinIdentities(c, fakeLookup("1000", "1000", "/home/user", map[string]string{"docker": "107"}))
	if err != nil {
		t.Fatal(err)
	}
	k := ids["kit"]
	if k.UID != 1000 || len(k.Groups) != 2 || k.Groups[0] != 1000 || k.Groups[1] != 107 || k.GroupNames[1] != "docker" || k.Home != "/home/user" {
		t.Fatalf("%+v", k)
	}
	for _, g := range k.Groups {
		if g == 27 {
			t.Fatal("sudo group present")
		}
	}
	if r := ids["root"]; r.UID != 0 || len(r.Groups) != 1 || r.Groups[0] != 0 {
		t.Fatalf("%+v", r)
	}
	// refuse on any mismatch
	if _, err := PinIdentities(c, fakeLookup("1500", "1000", "/home/user", map[string]string{"docker": "107"})); err == nil {
		t.Fatal("uid drift accepted")
	}
	if _, err := PinIdentities(c, fakeLookup("1000", "1001", "/home/user", map[string]string{"docker": "107"})); err == nil {
		t.Fatal("gid drift accepted")
	}
	if _, err := PinIdentities(c, fakeLookup("1000", "1000", "/home/user", map[string]string{})); err == nil {
		t.Fatal("missing docker group accepted")
	}
	c.RunAs["kit"] = RunAsConfig{User: "kit", UID: 1000, GID: 1000, ExtraGroups: []string{"sudo"}}
	if _, err := PinIdentities(c, fakeLookup("1000", "1000", "/home/user", map[string]string{"sudo": "27"})); err == nil {
		t.Fatal("sudo group granted")
	}
}
