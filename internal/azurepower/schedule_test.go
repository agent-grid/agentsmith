package azurepower

import (
	"net/http"
	"strings"
	"testing"
)

const testSchedule = "/subscriptions/" + testSub + "/resourceGroups/example/providers/Microsoft.DevTestLab/schedules/shutdown-computevm-build-1"

const goodSchedule = `{"id":"` + testSchedule + `","properties":{"status":"Enabled","taskType":"ComputeVmShutdownTask","dailyRecurrence":{"time":"0005"},` +
	`"timeZoneId":"UTC","provisioningState":"Succeeded","targetResourceId":"` + testVM + `"}}`

func TestSchedule(t *testing.T) {
	for name, c := range map[string]struct {
		old, new string
		want     Schedule
	}{
		"good":            {"", "", Schedule{true, "0005"}},
		"case of ids":     {"/resourceGroups/", "/RESOURCEGROUPS/", Schedule{true, "0005"}},
		"turned off":      {`"Enabled"`, `"Disabled"`, Schedule{false, "0005"}},
		"no status":       {`"status":"Enabled",`, ``, Schedule{false, "0005"}},
		"another VM":      {`virtualMachines/build-1"`, `virtualMachines/build-2"`, Schedule{true, ""}},
		"another task":    {"ComputeVmShutdownTask", "LabVmsStartupTask", Schedule{true, ""}},
		"another zone":    {`"UTC"`, `"Pacific Standard Time"`, Schedule{true, ""}},
		"not saved":       {"Succeeded", "Failed", Schedule{true, ""}},
		"weekly":          {`"dailyRecurrence":{"time":"0005"}`, `"weeklyRecurrence":{"weekdays":["Monday"],"time":"0005"}`, Schedule{true, ""}},
		"weekly as well":  {`"timeZoneId"`, `"weeklyRecurrence":{},"timeZoneId"`, Schedule{true, ""}},
		"weekly is null":  {`"timeZoneId"`, `"weeklyRecurrence":null,"timeZoneId"`, Schedule{true, "0005"}},
		"no such hour":    {`"0005"`, `"2405"`, Schedule{true, ""}},
		"no such minute":  {`"0005"`, `"0060"`, Schedule{true, ""}},
		"another writing": {`"0005"`, `"00:05"`, Schedule{true, ""}},
	} {
		f, c2 := newFake(t)
		f.on("GET", testSchedule, reply(200, strings.ReplaceAll(goodSchedule, c.old, c.new)))
		if c.old == "" {
			f.on("GET", testSchedule, reply(200, goodSchedule))
		}
		got, err := c2.Schedule(t.Context(), testVM)
		if err != nil || got != c.want {
			t.Errorf("%s: %+v, %v, want %+v", name, got, err, c.want)
		}
		if sent := f.sent(); len(sent) != 1 || sent[0].Query != "api-version=2018-09-15" || sent[0].Body != "" {
			t.Errorf("%s: sent %+v", name, sent)
		}
	}
}

func TestScheduleFails(t *testing.T) {
	for name, c := range map[string]struct {
		answer http.HandlerFunc
		code   string
	}{
		"no right":         {reply(403, azureError("AuthorizationFailed")), CodeForbidden},
		"none":             {reply(404, azureError("ResourceNotFound")), CodeNotFound},
		"not Azure's 404":  {reply(404, "not here"), CodeUnavailable},
		"throttled":        {reply(429, azureError("TooManyRequests")), CodeRateLimited},
		"another resource": {reply(200, strings.Replace(goodSchedule, `computevm-build-1"`, `computevm-build-2"`, 1)), CodeUnavailable},
		"no JSON":          {reply(200, "<html>"), CodeUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			f, client := newFake(t)
			f.on("GET", testSchedule, c.answer)
			got, err := client.Schedule(t.Context(), testVM)
			wantError(t, err, c.code, true)
			if got != (Schedule{}) {
				t.Errorf("got %+v", got)
			}
		})
	}
	f, client := newFake(t)
	_, err := client.Schedule(t.Context(), testVM+"/extensions/x")
	wantError(t, err, CodeInvalid, true)
	if len(f.sent()) != 0 {
		t.Error("asked with an id that is no VM's")
	}
}
