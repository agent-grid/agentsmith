package azure

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/agent-grid/agentsmith/internal/burst"
)

func TestCreateAnswers(t *testing.T) {
	rows := append([]answer{
		{"200", reply(200, "{}"), "", false},
		{"201", reply(201, "{}"), "", false},
		{"202", reply(202, ""), "", false},
		{"201 with a broken body", reply(201, "{"), "", false},
		{"201 cut off", cutOff(201), "", false}, // it was accepted all the same
		{"quota", failureText(409, "OperationNotAllowed", "Operation could not be completed as it results in exceeding approved Cores quota."), burst.CloudQuota, true},
		{"not allowed, no quota", failure(409, "OperationNotAllowed"), burst.CloudRefused, true},
		{"quota as a 403", failure(403, "QuotaExceeded"), burst.CloudQuota, true},
		{"address quota", failure(400, "PublicIPCountLimitReached"), burst.CloudQuota, true},
		{"no capacity", failure(409, "SkuNotAvailable"), burst.CloudQuota, true},
		{"no capacity in the zone", failure(409, "ZonalAllocationFailed"), burst.CloudQuota, true},
		{"name taken", failure(412, "PreconditionFailed"), burst.CloudRefused, true},
		// A create has no "not found": it is the subnet or the image.
		{"404 for a part", failure(404, "ResourceNotFound"), burst.CloudRefused, true},
	}, commonAnswers...)
	runAnswers(t, "PUT", vmsPath+"/"+testName, rows, func(ctx context.Context, p *Provider) error {
		return p.Create(ctx, testSpec)
	})
}

func TestCreateRequest(t *testing.T) {
	f, p := newFake(t)
	f.on("PUT", vmsPath+"/"+testName, reply(201, "{}"))
	wantErr(t, p.Create(t.Context(), testSpec), "", false)
	put := f.sent("PUT")[0]
	if put.Query != "api-version="+computeVersion || put.IfNoneMatch != "*" {
		t.Errorf("query %q, If-None-Match %q", put.Query, put.IfNoneMatch)
	}
	if strings.Contains(put.Body, testJIT) {
		t.Error("the runner config is outside the encoded custom data")
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(put.Body), &body); err != nil {
		t.Fatal(err)
	}
	at := func(path string) any {
		var v any = body
		for _, key := range strings.Split(path, ".") {
			if list, ok := v.([]any); ok && key == "0" && len(list) == 1 {
				v = list[0]
				continue
			}
			m, _ := v.(map[string]any)
			v = m[key]
		}
		return v
	}
	const nic = "properties.networkProfile.networkInterfaceConfigurations.0"
	const address = nic + ".properties.ipConfigurations.0.properties.publicIPAddressConfiguration"
	for path, want := range map[string]any{
		"location":                                                              "example",
		"identity":                                                              nil,
		"properties.userData":                                                   nil,
		"properties.osProfile.adminPassword":                                    nil,
		"properties.hardwareProfile.vmSize":                                     DefaultVMSize,
		"properties.osProfile.computerName":                                     testName,
		"properties.storageProfile.osDisk.name":                                 testName + "-os",
		"properties.storageProfile.imageReference.id":                           imagePath,
		"properties.storageProfile.osDisk.diffDiskSettings.option":              "Local",
		"properties.storageProfile.osDisk.diffDiskSettings.placement":           "NvmeDisk",
		"properties.storageProfile.osDisk.caching":                              "ReadOnly",
		"properties.osProfile.linuxConfiguration.disablePasswordAuthentication": true,
		"properties.networkProfile.networkApiVersion":                           "2022-11-01",
		nic + ".name":                    testName + "-nic",
		nic + ".properties.deleteOption": "Delete",
		nic + ".properties.ipConfigurations.0.properties.subnet.id": subnetPath,
		address + ".name":                    testName + "-ip",
		address + ".properties.deleteOption": "Delete",
		address + ".sku.name":                "Standard",
	} {
		if got := at(path); got != want {
			t.Errorf("%s = %v, want %v", path, got, want)
		}
	}
	for _, part := range []string{"tags", nic + ".tags", address + ".tags"} {
		tags, _ := at(part).(map[string]any)
		if len(tags) != 3 || tags["agentsmith-burst"] != testInstall || tags["agentsmith-vm"] != testRow || tags["agentsmith-expires"] != "2030-01-02T06:04:05Z" {
			t.Errorf("%s = %v", part, tags)
		}
	}
	encoded, _ := at("properties.osProfile.customData").(string)
	custom, err := base64.StdEncoding.DecodeString(encoded)
	if want := `{"expires":"2030-01-02T06:04:05Z","jit_config":"` + testJIT + `"}`; err != nil || string(custom) != want {
		t.Error("custom data is not the end time and the runner config")
	}
	keys, _ := at("properties.osProfile.linuxConfiguration.ssh.publicKeys").([]any)
	if len(keys) != 1 {
		t.Fatalf("%d SSH keys, want 1", len(keys))
	}
	data, _ := keys[0].(map[string]any)["keyData"].(string)
	if key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(data)); err != nil || key.Type() != ssh.KeyAlgoRSA {
		t.Errorf("not an RSA key: %v", err)
	} else if n := key.(ssh.CryptoPublicKey).CryptoPublicKey().(*rsa.PublicKey).N; n.Sign() <= 0 || n.BitLen() != 2048 {
		t.Errorf("a key of %d bits, sign %d", n.BitLen(), n.Sign())
	}
}

func TestCreateRefusesBadSpecsWithoutASingleRequest(t *testing.T) {
	for name, change := range map[string]func(*burst.VMSpec){
		"foreign name":   func(s *burst.VMSpec) { s.Name = burst.VMName(otherInst, testRow) },
		"path in name":   func(s *burst.VMSpec) { s.Name += "/../x" },
		"no end":         func(s *burst.VMSpec) { s.Expires = time.Time{} },
		"no config":      func(s *burst.VMSpec) { s.JITConfig = burst.Secret{} },
		"config too big": func(s *burst.VMSpec) { s.JITConfig = burst.NewSecret(strings.Repeat("x", maxCustomData)) },
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newFake(t)
			spec := testSpec
			change(&spec)
			wantErr(t, p.Create(t.Context(), spec), burst.CloudRefused, true)
			if len(f.requests) != 0 {
				t.Error("sent a request")
			}
		})
	}
}

func TestGetStates(t *testing.T) {
	for azure, want := range map[string]burst.VMState{
		"Creating": burst.VMStarting, "Succeeded": burst.VMRunning, "Updating": burst.VMRunning,
		"Failed": burst.VMFailed, "Canceled": burst.VMFailed, "Deleting": burst.VMDeleting,
		// It exists and costs money, and nothing says it failed.
		"SomethingNew": burst.VMRunning,
	} {
		t.Run(azure, func(t *testing.T) {
			f, p := newFake(t)
			f.on("GET", vmsPath+"/"+testName, reply(200, vmBody(testName, azure)))
			vm, err := p.Get(t.Context(), testName)
			wantErr(t, err, "", false)
			if vm != (burst.VM{Name: testName, State: want, Expires: testNow.Add(3 * time.Hour)}) {
				t.Errorf("got %+v", vm)
			}
		})
	}
}

func TestGetAnswers(t *testing.T) {
	rows := append([]answer{
		{"404 for the VM", failure(404, "ResourceNotFound"), burst.CloudNotFound, true},
		{"404 for something else", failure(404, "NotFound"), burst.CloudRefused, true},
		{"empty", reply(200, ""), burst.CloudUnavailable, false},
		{"broken", reply(200, "{"), burst.CloudUnavailable, false},
		{"no state", reply(200, `{"name":"`+testName+`"}`), burst.CloudUnavailable, false},
		{"another VM", reply(200, vmBody(burst.VMName(testInstall, "bbbbbbbbbbbb"), "Succeeded")), burst.CloudUnavailable, false},
		{"cut off", cutOff(200), burst.CloudUnavailable, false},
		{"oversized", oversized, burst.CloudUnavailable, false},
	}, commonAnswers...)
	runAnswers(t, "GET", vmsPath+"/"+testName, rows, getVM)
}

func TestDeleteAnswers(t *testing.T) {
	rows := append([]answer{
		{"200", reply(200, ""), "", false},
		{"202", reply(202, ""), "", false},
		{"204", reply(204, ""), "", false},
		{"404 for the VM", failure(404, "ResourceNotFound"), "", false},
	}, commonAnswers...)
	runAnswers(t, "DELETE", vmsPath+"/"+testName, rows, func(ctx context.Context, p *Provider) error {
		return p.Delete(ctx, testName)
	})
}

func TestGetAndDeleteRefuseForeignNames(t *testing.T) {
	for _, name := range []string{"", "web-1", burst.VMName(otherInst, testRow), testName + "-old", testName + "/../web-1", strings.ToUpper(testName)} {
		f, p := newFake(t)
		_, err := p.Get(t.Context(), name)
		wantErr(t, err, burst.CloudRefused, true)
		wantErr(t, p.Delete(t.Context(), name), burst.CloudRefused, true)
		if len(f.requests) != 0 {
			t.Errorf("sent a request for %q", name)
		}
	}
}

func TestList(t *testing.T) {
	second := burst.VMName(testInstall, "bbbbbbbbbbbb")
	f, p := newFake(t)
	f.on("GET", vmsPath, inTurn(
		reply(200, page(f.url+vmsPath+"?api-version=x&$skiptoken=2",
			vmBody(testName, "Succeeded"), vmBody("web-1", "Succeeded"),
			vmBody(burst.VMName(otherInst, testRow), "Succeeded"), vmBody(testName+"-old", "Succeeded"))),
		// An empty page is not the last one.
		reply(200, page(f.url+vmsPath+"?api-version=x&$skiptoken=3")),
		reply(200, page("", `{"name":"`+strings.ToUpper(second)+`","tags":{"agentsmith-expires":"soon"},"properties":{"provisioningState":"Creating"}}`)),
	))
	got, err := p.List(t.Context())
	wantErr(t, err, "", false)
	want := []burst.VM{{Name: testName, State: burst.VMRunning, Expires: testNow.Add(3 * time.Hour)}, {Name: second, State: burst.VMStarting}}
	if !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if gets := f.sent("GET"); len(gets) != 3 || !strings.Contains(gets[2].Query, "skiptoken=3") {
		t.Errorf("requests %+v", gets)
	}
}

func listVMs(ctx context.Context, p *Provider) error {
	vms, err := p.List(ctx)
	if err != nil && vms != nil {
		panic("a list that failed returned VMs")
	}
	return err
}

func TestListAnswers(t *testing.T) {
	runAnswers(t, "GET", vmsPath, append([]answer{
		{"empty", reply(200, page("")), "", false},
		{"404 is never not found", failure(404, "ResourceNotFound"), burst.CloudRefused, true},
		{"no value", reply(200, "{}"), burst.CloudUnavailable, false},
		{"a VM without a state", reply(200, page("", `{"name":"`+testName+`"}`)), burst.CloudUnavailable, false},
		{"a VM without a name", reply(200, page("", "{}")), burst.CloudUnavailable, false},
		{"broken", reply(200, `{"value":[`), burst.CloudUnavailable, false},
		{"oversized", oversized, burst.CloudUnavailable, false},
		{"next page on another host", reply(200, page("https://example.com"+vmsPath, vmBody(testName, "Succeeded"))), burst.CloudUnavailable, false},
		{"next page with a user", reply(200, page("http://user@127.0.0.1"+vmsPath)), burst.CloudUnavailable, false},
	}, commonAnswers...), listVMs)
}

func TestListFailsWhenALaterPageDoes(t *testing.T) {
	f, p := newFake(t)
	next := f.url + vmsPath + "?p=2"
	f.on("GET", vmsPath, inTurn(reply(200, page(next, vmBody(testName, "Succeeded"))), failure(500, "InternalServerError")))
	wantErr(t, listVMs(t.Context(), p), burst.CloudUnavailable, false)
	// A page that links to itself must end too.
	f.on("GET", vmsPath, reply(200, page(next)))
	wantErr(t, listVMs(t.Context(), p), burst.CloudUnavailable, false)
}

func TestNextPageKeepsTheBaseHost(t *testing.T) {
	p, err := New(testConfig(), testSecret)
	if err != nil {
		t.Fatal(err)
	}
	for link, want := range map[string]string{
		managementURL + "/x?p=2":         managementURL + "/x?p=2",
		managementURL + ":443/x?p=2":     managementURL + "/x?p=2",
		"http://management.azure.com/x":  "",
		managementURL + ":8443/x":        "",
		managementURL + ".example.com/x": "",
		"//example.com/x":                "",
		"/x":                             "",
	} {
		if got, _ := p.nextPage(link); got != want {
			t.Errorf("%s: got %q, want %q", link, got, want)
		}
	}
}

func TestCheck(t *testing.T) {
	ok := map[string]answer{
		"token": {h: reply(200, tokenBody(testToken, 3600))},
		"image": {h: reply(200, `{"id":"x"}`)},
		"list":  {h: reply(200, page(""))},
	}
	for _, row := range []struct {
		name, part string
		answer
	}{
		{"all fine", "", answer{}},
		{"credential", "token", answer{h: reply(401, "{}"), code: burst.CloudCredential, definite: true}},
		{"image refused", "image", answer{h: failure(403, "AuthorizationFailed"), code: burst.CloudCredential, definite: true}},
		{"image missing", "image", answer{h: failure(404, "ResourceNotFound"), code: burst.CloudNotFound, definite: true}},
		{"image broken", "image", answer{h: reply(200, "{"), code: burst.CloudUnavailable}},
		{"list refused", "list", answer{h: failure(403, "AuthorizationFailed"), code: burst.CloudCredential, definite: true}},
		{"group missing", "list", answer{h: failure(404, "ResourceGroupNotFound"), code: burst.CloudRefused, definite: true}},
	} {
		t.Run(row.name, func(t *testing.T) {
			f, p := newFake(t)
			for part, path := range map[string]string{"token": "POST " + tokenPath, "image": "GET " + imagePath, "list": "GET " + vmsPath} {
				f.handlers[path] = ok[part].h
				if part == row.part {
					f.handlers[path] = row.h
				}
			}
			wantErr(t, p.Check(t.Context()), row.code, row.definite)
			if len(f.sent("PUT"))+len(f.sent("DELETE"))+len(f.sent("POST")) != 0 {
				t.Error("Check wrote something")
			}
		})
	}
}
