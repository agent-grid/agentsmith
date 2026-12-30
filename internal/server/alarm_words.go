package server

import (
	"cmp"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/redact"
	"github.com/agent-grid/agentsmith/internal/store"
)

// alarmRule is what an alert is for a person (SPEC.md §3.11). An event is what
// is heard as one thing: a code of its own for each machine, unless said else.
type alarmRule struct {
	level int    // alarmNotSent, alarmInfo or alarmAct
	event string // "": the code
	rank  int    // within the event; a higher one sounds again
	fleet bool   // one event for all machines; text has {affected} then
	text  string // what is wrong, what it affects, what to do
	ended string // when it is no longer raised; "": made from text
	due   string // the extra message before a due time, with {time} and {affected}
	gone  string // said too when one of the affected machines was removed
	alone bool   // never in one message with others
	// once: it happened, and doesn't last. Each is told one time, without repeats
	// and without an end.
	once bool
	// several is for more than one of them, with {n}: of what lasts, in one alarm;
	// of what happened once, in the same look, with {affected} too.
	several string
	// azure: while the sign-in to Azure fails, that alarm says more, and this one
	// isn't repeated.
	azure bool
}

const (
	alarmNotSent = iota // stays on the dashboard, and keeps an open event open
	alarmInfo           // silent, once
	alarmAct            // with sound, every hour, and when it is over
)

type alarmCode struct{ code, severity string }

const (
	alarmGuard  = "guard"
	azureSignIn = "azure_sign_in"
)

// alarmRules is the one table: every code of an alert at every severity it can
// have.
var alarmRules = func() map[alarmCode]alarmRule {
	crit, warn := mcp.SeverityCritical, mcp.SeverityWarning
	act := func(text string) alarmRule { return alarmRule{level: alarmAct, text: text} }
	many := func(text, several string) alarmRule { return alarmRule{level: alarmAct, text: text, several: several} }
	info := func(text string) alarmRule { return alarmRule{level: alarmInfo, text: text} }
	const offList = "Once a removed machine is off in Azure, take it off the scaler's list."
	guard := func(rank int, text string) alarmRule {
		return alarmRule{level: alarmAct, event: alarmGuard, rank: rank, fleet: true, text: text, alone: true,
			// The watch can also have been turned off.
			ended: "The alarm about shutdown times is no longer raised.", gone: offList}
	}
	ends := guard(3, "Shutdown times aren't being renewed, or are too close. {affected}Azure turns off those that are on, with their jobs. Repair the job that renews them; for a machine set aside, whoever holds it moves its time on.")
	ends.due = "At {time} Azure turns off those that are on, with their jobs. {affected}Repair the job that renews their shutdown times, or move the time on in Azure now."
	silent := guard(2, "Shutdown times aren't being renewed or are missing. {affected}Machines may not start. Repair the job that renews them.")
	unread := guard(1, "Shutdown times can't be checked, so nobody knows whether they are renewed. {affected}Check AgentSmith's access to Azure first; the dashboard shows the cause.")
	silent.azure, unread.azure = true, true
	t := map[alarmCode]alarmRule{
		{"guard_ends", crit}:   ends,
		{"guard_silent", crit}: silent,
		{"guard_unread", crit}: unread,
		{"guard_unread", warn}: {event: alarmGuard, rank: 1, fleet: true},

		{"guard_missing", crit}: {level: alarmAct, fleet: true, text: "Machines have no working shutdown time in Azure, so nothing turns them off if AgentSmith stops. {affected}Set one in Azure for each.", gone: offList},
		{"guard_missing", warn}: {fleet: true},

		{mcp.KindMachineOffline, crit}: act("It no longer reports, and its runners take no jobs. Check that it is on and has a network."),
		{mcp.KindRunnerFailing, crit}: many("A runner keeps failing and isn't started again. The machine takes fewer jobs or none. Look at that runner's log on the machine.",
			"{n} runners keep failing and aren't started again. The machine takes fewer jobs or none. Look at their logs on the machine."),
		{mcp.KindQueueRising, crit}: many("Jobs have waited over 30 minutes for a machine. Look on the dashboard at what they wait for.",
			"Jobs in {n} queues have waited over 30 minutes for a machine. Look on the dashboard at what they wait for."),
		{mcp.KindReleaseJobWaiting, crit}: many("A release job has waited over 5 minutes, and no runner has taken it. Check that the release machine is on and its runner is connected.",
			"{n} release jobs have waited over 5 minutes, and no runner has taken them. Check that the release machines are on and their runners are connected."),
		{mcp.KindReleaseJobRefused, crit}: {level: alarmAct, once: true, text: "A release job failed before its first step. The machine may have refused it. Look at “Set up runner” in the job's log, fix the cause, and run the job again.",
			several: "{n} release jobs failed before their first step. Their machines may have refused them. Look at “Set up runner” in the jobs' logs, fix the cause, and run the jobs again."},
		{mcp.KindLoadHigh, crit}: many("The machines can't keep up with the planned number of merges, so jobs will wait. Add machines or lower the target.",
			"The machines of {n} pools can't keep up with the planned number of merges, so jobs will wait. Add machines or lower the target."),
		{mcp.KindAgentBehind, crit}:       act("The dashboard refuses its agent because their versions don't fit. The machine reports nothing. Upgrade the older of the two."),
		{mcp.KindDiskFull, crit}:          act("A disk is almost full, and jobs there will fail. Free some space."),
		{mcp.KindMemoryPressure, crit}:    act("It has been short of memory for over an hour, and jobs there are slow or fail. Run fewer jobs on it at a time."),
		{mcp.KindGitHubTokenSource, crit}: act("The access to GitHub can't be renewed, and nothing else reads GitHub. Job data goes stale. Check the token source in Settings."),
		{mcp.KindRepoExposed, crit}: many("Code from strangers can reach machines of the fleet through an open repository. Drain those machines; see the dashboard.",
			"Code from strangers can reach machines of the fleet through {n} open repositories. Drain those machines; see the dashboard."),
		{mcp.KindBurstUnknown, crit}:     act("It can't be read which on-demand machines exist. Some may cost money, and none is deleted. Look in Azure."),
		{mcp.KindBurstPaused, crit}:      act("On-demand machines are paused because a stored credential was refused. Store a new one, then resume."),
		{mcp.KindBurstUnreachable, crit}: act("On-demand machines may cost money and can't be deleted from here. Check the access to Azure, or delete them there."),
		{mcp.KindBurstCleanup, crit}: many("On-demand machines that should be gone may still cost money. Check the access to Azure, or delete them there.",
			"On-demand machines that should be gone may still cost money, for {n} reasons. Check the access to Azure, or delete them there."),

		{"job_lost", crit}: {level: alarmAct, once: true, text: "At least one job was lost when the machine was stopped. Find it on the dashboard, look for others on that machine, and run them again.",
			several: "At least {n} jobs were lost when machines were stopped: {affected}. Find them on the dashboard, look for others on those machines, and run them again."},
		{jobNotTaken, crit}: {level: alarmAct, once: true, text: jobNotTakenText,
			several: "GitHub gave up on {n} jobs because no runner took them. Run them again."},
		{azureSignIn, crit}: {level: alarmAct, rank: 2, text: "The sign-in to Azure fails. Nothing can be read or done there: no start, no stop, no check of shutdown times. Check the certificate and the app in Azure."},
		// azure_sign_in takes its place once Azure refuses it: worse, not over.
		{"certificate", crit}:   {level: alarmAct, event: azureSignIn, rank: 1, text: "The certificate for Azure has ended. Without a new one nothing can be read or done there. Install a new one."},
		{"limit_reached", warn}: act("Jobs wait, and no machine is started because the daily cost limit is reached. Raise it, or wait for the next day in the server's time zone."),
		{"hands_off_wait", warn}: many("Jobs wait for this machine, which was set aside, and no other fits. Give it back, or add another machine.",
			"{n} kinds of jobs wait for this machine, which was set aside, and no other fits. Give it back, or add another machine."),
		{"start_unresolved", warn}: act("It isn't known how its start ended. It may cost money without taking jobs. Look at it in Azure."),
		{"stop_slow", warn}:        act("It was asked to turn off and hasn't confirmed it. It may still cost money. Look at it in Azure."),

		{"runners_stale", warn}: {level: alarmInfo, fleet: true, text: "GitHub's list of runners is too old, so machines are left as they are. {affected}Check the access to GitHub."},
		{"certificate", warn}:   info("The certificate for Azure ends in less than two weeks. Without a new one nothing can be read or done there then."),
		{"no_effect", warn}: {level: alarmInfo, once: true, text: "Its start or stop had no effect. It isn't tried again at once. Look at it in Azure.",
			several: "{n} starts or stops had no effect: {affected}. They aren't tried again at once. Look at them in Azure."},
		{"listeners_short", warn}: {level: alarmInfo, once: true, text: "It started, but not all of its runners came back. Some jobs may wait longer. Check its runners.",
			several: "{n} starts didn't bring all runners back: {affected}. Some jobs may wait longer. Check the runners."},
		{"vm_gone", warn}: info("Azure no longer knows this machine. Take it off the list, or correct its Azure id."),
		{"hands_off", warn}: {level: alarmInfo, once: true, // an emergency release; the others last
			text: "It is or was set aside, and somebody should look at that. The dashboard shows the reason."},
		{"start_slow", warn}:      info("Its start takes longer than usual. It already costs money. Look at it if this goes on."),
		{"stop_late", warn}:       info("It should be off, and no stop was sent. It costs money meanwhile. Look at it on the dashboard."),
		{"labels_not_back", warn}: info("It was held before a stop, and its runners didn't get their job labels back. It takes no jobs. Check the program that changes the labels."),
		{"hold_not_set", warn}:    info("It should be stopped, but GitHub doesn't show that its runners' job labels are off. It costs money meanwhile. Check the program that changes the labels."),
		{"stop_check_slow", warn}: info("It stays on because its jobs couldn't be checked in time. It costs money meanwhile."),
		{"stop_unproven", warn}:   info("It should be off, but for hours AgentSmith couldn't prove that its runners have no job, so it isn't stopped. It costs money meanwhile. The dashboard shows the cause."),
		{"last_on_budget", warn}:  info("It stays on without a job, because starting it again would pass the daily cost limit. Raise the limit to change that."),
		{"power_unknown", warn}:   info("It may still be running and costing money. Nobody can say whether it is on, so it isn't stopped. Look at it in Azure."),
		{"cant_read", warn}:       info("Its state can't be read, so it isn't started or stopped by itself. The dashboard shows the cause."),
		{"jobs_stale", warn}:      info("The list of waiting jobs is too old, so no machine is started or stopped. Check the access to GitHub."),
		{"queue_not_read", warn}:  info("Not every waiting job is known, so no machine is stopped. They cost money meanwhile. Check the access to GitHub."),
		{"starts_held", warn}:     info("Starts of machines are held back until GitHub allows more requests. Jobs wait a little longer. Nothing to do."),
		{mcp.KindCostLimit, warn}: info("Today's machines have reached the daily cost limit. Nothing is stopped by it."),
	}
	// These warnings stay on the dashboard.
	for _, code := range []string{mcp.KindMachineOffline, mcp.KindRunnerFailing, mcp.KindQueueRising, mcp.KindReleaseJobRefused, mcp.KindLoadHigh, mcp.KindAgentBehind, mcp.KindDiskFull,
		mcp.KindGitHubSyncStale, mcp.KindQueueReadStale, mcp.KindRunUnread, mcp.KindQueueIncomplete, mcp.KindRepoExposed, mcp.KindMemoryPressure, mcp.KindJobsSlow,
		mcp.KindObservedRunnerExposed, mcp.KindGitHubTokenSource, mcp.KindBurstCleanup, mcp.KindBurstClock, mcp.KindBurstBlind, newExclusion, jobNotTaken} {
		t[alarmCode{code, warn}] = alarmRule{}
	}
	return t
}()

// ruleOf never drops a critical alert, also when the table lacks it.
func ruleOf(code, severity string) alarmRule {
	r, ok := alarmRules[alarmCode{code, severity}]
	if !ok && severity == mcp.SeverityCritical {
		r = alarmRule{level: alarmAct, text: "Something needs a person now. Open the dashboard and look at what needs attention."}
	}
	if r.event == "" {
		r.event = code
	}
	r.rank += 10 * r.level // act now is above every rank of an information
	return r
}

// toldAs is the rule of a code at the level it is told at.
func toldAs(code string, act bool) alarmRule {
	for _, sev := range []string{mcp.SeverityCritical, mcp.SeverityWarning} {
		// Only what the table has: ruleOf makes a rule for any critical code.
		if r, ok := alarmRules[alarmCode{code, sev}]; ok && r.level != alarmNotSent && r.level == alarmAct == act {
			return ruleOf(code, sev)
		}
	}
	return ruleOf("", mcp.SeverityCritical)
}

const (
	alarmNameMax  = 20
	alarmAffected = 8 // names in one message
	// Telegram takes 4096 characters.
	alarmSummaryMax = 3800
)

var (
	alarmNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _-]{0,19}$`)
	addressRE   = regexp.MustCompile(`^[0-9]*$|[0-9]+([-_.][0-9]+){3}|([0-9A-Fa-f]{2}[-_:]){5}|([0-9A-Fa-f]{4}\.){2}|:.*:`)
)

// alarmName is alarmShort of a machine's name, or a neutral one.
func alarmName(id, display string) string {
	return cmp.Or(alarmShort(display), "machine-"+shortHash(id)[:4])
}

// alarmShort is the first part of a machine's name, "" where that could be an
// address, a user or nothing readable.
func alarmShort(display string) string {
	s := redact.String(strings.TrimSpace(display))
	_, ipErr := netip.ParseAddr(strings.Trim(s, "[]"))
	_, macErr := net.ParseMAC(s)
	if i := strings.LastIndexByte(s, '@'); i >= 0 {
		s = s[i+1:]
	}
	address := addressRE.MatchString(s) // of the whole name: a cut one can hide a part
	if i := strings.IndexFunc(s, func(r rune) bool { return !strings.ContainsRune("-_", r) && !(r < 128 && isAlnum(byte(r))) }); i >= 0 {
		s = s[:i]
	}
	if s = strings.Trim(s[:min(len(s), alarmNameMax)], "-_"); s == "" || address || ipErr == nil || macErr == nil || addressRE.MatchString(s) {
		return ""
	}
	return s
}

func isAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// What else a message says.
const (
	alarmNoteLeft   = "The machine was removed from AgentSmith or shut down on purpose."
	alarmNoteUnseen = "Whether it is still so can't be checked right now."
	alarmRemoved    = "a removed machine" // whose name can't be said
)

// alarmWho are machines as a message names them.
type alarmWho struct {
	names   []string
	removed bool // one of them was removed
	// several is how many machines a name stands for, where it is more than one.
	several map[string]int
}

// affected are the machines of items, sorted, those of one name together. count:
// with how many of the items are about them, where that is more than one each.
func (f alarmFleet) affected(items []store.AlarmItem, count bool) (who alarmWho) {
	type called struct {
		name    string // "": none that can be said
		removed bool
	}
	ids, about := map[called]map[string]bool{}, map[called]int{}
	for _, it := range items {
		if it.Machine == "" {
			continue
		}
		m, there := f.names[it.Machine]
		c := called{m.Short, false}
		if !there {
			c = called{f.removed[it.Machine], true}
		}
		if ids[c] == nil {
			ids[c] = map[string]bool{}
		}
		ids[c][it.Machine] = true
		about[c]++
	}
	for c, n := range about {
		who.removed = who.removed || c.removed
		machines := len(ids[c])
		s, more := c.name, "" // more goes behind the name, in brackets
		switch {
		case s == "" && machines == 1:
			s = alarmRemoved
		case s == "":
			s = fmt.Sprintf("%d removed machines", machines)
		case machines > 1 && c.removed:
			more = fmt.Sprintf("%d removed machines", machines)
		case machines > 1:
			more = fmt.Sprintf("%d machines", machines)
		case c.removed:
			more = "removed"
		}
		if count && n > machines {
			more = strings.TrimPrefix(fmt.Sprintf("%s, %d", more, n), ", ")
			if machines > 1 { // two numbers: say what this one is, never 1 here
				more += " alerts"
			}
		}
		if more != "" {
			s += " (" + more + ")"
		}
		who.names = append(who.names, s)
		if machines > 1 {
			if who.several == nil {
				who.several = map[string]int{}
			}
			who.several[s] = machines
		}
	}
	slices.Sort(who.names)
	return who
}

// alarmText is the message that waits about a, in words of the table alone.
// who are the affected machines, n is how many things it is about, and
// note is "" or an alarmNote.
func alarmText(a *store.Alarm, code string, who alarmWho, n int, note string) string {
	r, affected := toldAs(code, a.Act), who.text()
	head, text, tail := "ACT NOW", r.text, ""
	if n > 1 && !r.once && !r.fleet {
		if text = strings.Replace(r.several, "{n}", fmt.Sprint(n), 1); text == "" {
			text = r.text + fmt.Sprintf(" This is so %d times.", n)
		}
	}
	switch {
	case a.Pending == store.AlarmOver:
		head = fmt.Sprintf("ALARM ENDED (%s to %s)", alarmTimeText(a.FirstSeen), alarmTimeText(a.OverAt))
		// Why it ended isn't known: it may be repaired, or not watched any more.
		if text = r.ended; text == "" {
			what, _, _ := strings.Cut(r.text, ". ")
			text = "This alarm is no longer raised: “" + strings.TrimSuffix(what, ".") + ".”"
		}
		text = strings.TrimSpace(note + " " + text)
	case !a.Act:
		head = "FOR INFORMATION"
	case a.Pending == store.AlarmDue && r.due != "":
		text = strings.Replace(r.due, "{time}", a.DueAt.UTC().Format("15:04")+" UTC", 1)
	case a.Pending == store.AlarmRepeat && a.Flapping:
		head, tail = "KEEPS COMING AND GOING since "+alarmTimeText(a.FirstSeen), " It is raised right now."
		if a.Gone {
			tail = " It isn't raised right now. Its end is told after an hour of quiet."
		}
	case a.Pending == store.AlarmRepeat:
		head = "STILL OPEN since " + alarmTimeText(a.FirstSeen)
		if note != "" {
			tail = " " + note
		}
	case a.Flapping:
		tail = " It keeps coming and going, so its end is told only after an hour of quiet."
	}
	if r.gone != "" && a.Pending != store.AlarmOver && who.removed {
		text += " " + r.gone
	}
	if strings.Contains(text, "{affected}") {
		text = strings.TrimSpace(strings.Replace(text, "{affected}", "Affected: "+affected+". ", 1))
	} else if a.MachineID != "" && len(who.names) > 0 {
		text = strings.Replace(affected, "a removed", "A removed", 1) + ": " + text
	}
	return fmt.Sprintf("%s · No. %d\n%s%s", head, a.ID, text, tail)
}

// alarmSeveral is one message about all of rows, which happened once each.
// who are their machines.
func alarmSeveral(rows []*store.Alarm, code string, who alarmWho) string {
	r, head := toldAs(code, rows[0].Act), "FOR INFORMATION"
	if rows[0].Act {
		head = "ACT NOW"
	}
	var ids []string
	for _, a := range rows {
		ids = append(ids, fmt.Sprint(a.ID))
	}
	text := strings.NewReplacer("{n}", fmt.Sprint(len(rows)), "{affected}", who.text()).Replace(r.several)
	return fmt.Sprintf("%s · No. %s\n%s", head, strings.Join(ids, ", "), text)
}

// text lists the names, as many as fit, and how many machines the rest are.
func (who alarmWho) text() string {
	if len(who.names) == 0 {
		return "several machines"
	}
	fit := min(len(who.names), alarmAffected)
	out, more := strings.Join(who.names[:fit], ", "), 0
	for _, s := range who.names[fit:] {
		more += max(1, who.several[s])
	}
	if more > 0 {
		out += fmt.Sprintf(" and %d more", more)
	}
	return out
}

func alarmTimeText(t time.Time) string { return t.UTC().Format("2 Jan 15:04") + " UTC" }

// alarmSummary is many alarms in one message, and how many of them fit.
func alarmSummary(texts []string) (string, int) {
	if len(texts) == 1 {
		return texts[0], 1
	}
	out := fmt.Sprintf("%d messages at once:", len(texts))
	for i, t := range texts {
		if utf8.RuneCountInString(out)+utf8.RuneCountInString(t) > alarmSummaryMax {
			return out + fmt.Sprintf("\n\nThe other %d come next.", len(texts)-i), i
		}
		out += "\n\n" + t
	}
	return out, len(texts)
}
