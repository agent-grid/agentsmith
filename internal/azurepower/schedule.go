package azurepower

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
)

// The VM's own daily shutdown ("auto-shutdown"), a resource beside the VM. This
// package only reads it: whoever keeps moving it on stays its one owner. That is the
// keeper for the machines in its list (SPEC.md §3.12).

// https://learn.microsoft.com/en-us/rest/api/dtl/global-schedules/get?view=rest-dtl-2018-09-15
const scheduleVersion = "2018-09-15"

// Schedule is one answer of Client.Schedule.
type Schedule struct {
	Enabled bool
	// Clock is the time of day in UTC at which Azure turns the VM off, as
	// "HHMM". It is "" unless the schedule is a daily shutdown of this very
	// VM, in UTC, that Azure has fully saved.
	Clock string
}

var clockRE = regexp.MustCompile(`^([01][0-9]|2[0-3])[0-5][0-9]$`)

// scheduleID is where Azure keeps the shutdown of a VM; vmID is valid.
func scheduleID(vmID string) string {
	m := vmRE.FindStringSubmatch(vmID)
	return "/subscriptions/" + m[1] + "/resourceGroups/" + m[2] + "/providers/Microsoft.DevTestLab/schedules/shutdown-computevm-" + m[3]
}

// ScheduleURL is the path and query of a VM's shutdown schedule; vmID is valid.
func ScheduleURL(vmID string) string {
	return scheduleID(vmID) + "?api-version=" + scheduleVersion
}

// Schedule is the VM's shutdown schedule, as of now. CodeNotFound: it has none.
func (c *Client) Schedule(ctx context.Context, vmID string) (Schedule, error) {
	var answer json.RawMessage
	if err := c.do(ctx, opSchedule, vmID, &answer, nil); err != nil {
		return Schedule{}, err
	}
	return ParseSchedule(vmID, answer)
}

// ParseSchedule reads Azure's answer about the schedule of a VM; vmID is valid.
func ParseSchedule(vmID string, body []byte) (Schedule, error) {
	var answer struct {
		ID         string `json:"id"`
		Properties struct {
			Status string `json:"status"`
			Task   string `json:"taskType"`
			Zone   string `json:"timeZoneId"`
			Target string `json:"targetResourceId"`
			Saved  string `json:"provisioningState"`
			Daily  struct {
				Time string `json:"time"`
			} `json:"dailyRecurrence"`
			Weekly *struct{} `json:"weeklyRecurrence"`
			Hourly *struct{} `json:"hourlyRecurrence"`
		} `json:"properties"`
	}
	// Another resource's answer is none.
	if json.Unmarshal(body, &answer) != nil || !strings.EqualFold(answer.ID, scheduleID(vmID)) {
		return Schedule{}, &Error{Code: CodeUnavailable, Definite: true}
	}
	p := answer.Properties
	out := Schedule{Enabled: strings.EqualFold(p.Status, "Enabled")}
	if strings.EqualFold(p.Target, vmID) && strings.EqualFold(p.Task, "ComputeVmShutdownTask") && strings.EqualFold(p.Zone, "UTC") &&
		strings.EqualFold(p.Saved, "Succeeded") && p.Weekly == nil && p.Hourly == nil && clockRE.MatchString(p.Daily.Time) {
		out.Clock = p.Daily.Time
	}
	return out, nil
}
