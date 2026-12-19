package web

import (
	"strings"
	"testing"
)

func TestTelegramCardSettingsMountedAndInteractive(t *testing.T) {
	out := runConnectJS(t, confirmDOM+`
const { default: assert } = await import("node:assert/strict");
const { view } = await import("./js/pages/settings.js");
const { telegramCard } = await import("./js/pages/telegram.js");

// Settings page mounts the Telegram notifications card alongside GitHub and Connect.
const st = await api.settings();
assert.ok(st.telegram, "mock getSettings() should populate telegram");
view({ ...ctx, main: document.body }, st);
const card = byId("telegram-settings");
assert.ok(card, "telegram-settings card mounted on Settings page");
const fullText = text(card);
for (const want of [
  "Telegram notifications",
  "No bot token saved",
  "Enable Telegram notifications",
  "Chat ID",
  "CI notification granularity",
  "Save settings",
  "Send test message",
  "Send backup now",
  "Daily compressed DB backup",
  "Daily backup time",
  "Runner failing",
]) {
  assert.ok(fullText.includes(want), "card missing: " + want);
}
assert.equal(byId("tg-backup-hour").value, "3");
assert.ok(!fullText.includes("null") && !fullText.includes("undefined"), "stray null/undefined in card: " + fullText);

// Saving a bot token calls PUT /api/ui/settings/telegram-token, clears input, and updates status.
byId("tg-token").value = "123456:TESTTELEGRAMTOKEN_mock";
await byId("tg-token-save").listeners.click[0]();
assert.equal(byId("tg-token").value, "");
assert.ok(text(byId("tg-token-status")).includes("Bot token configured"));
assert.equal(byId("tg-token-clear").disabled, false);
assert.ok(text(byId("tg-token-msg")).includes("Bot token saved."));

// Client-side validation catches missing chat_id when enabled.
byId("tg-enabled").checked = true;
byId("tg-chat-id").value = "";
await byTag(card, "form").listeners.submit[0]({ preventDefault() {} });
assert.ok(text(byId("tg-msg")).includes("chat ID"));

// Saving valid Telegram settings persists via PATCH /api/ui/settings.
byId("tg-chat-id").value = "-1001234567890";
byId("tg-commands").checked = true;
byId("tg-backup-enabled").checked = true;
byId("tg-backup-hour").value = "0";
byId("tg-ci-granularity").value = "both";
byId("tg-notify-ci-start").checked = true;
await byTag(card, "form").listeners.submit[0]({ preventDefault() {} });
assert.ok(text(byId("tg-msg")).includes("Telegram settings saved."));
const updated = await api.settings();
assert.equal(updated.telegram.enabled, true);
assert.equal(updated.telegram.chat_id, "-1001234567890");
assert.equal(updated.telegram.commands_enabled, true);
assert.equal(updated.telegram.backup_enabled, true);
assert.equal(updated.telegram.backup_hour, 0);
assert.equal(byId("tg-backup-hour").value, "0");
assert.equal(updated.telegram.ci_granularity, "both");
assert.equal(updated.telegram.notify_ci_start, true);

// Sending a test message calls POST /api/ui/settings/telegram-test and renders status.
await byId("tg-test").listeners.click[0]();
assert.ok(text(byId("tg-msg")).includes("Test message sent."));

// Sending a DB backup calls POST /api/ui/settings/telegram-backup and renders filename.
await byId("tg-backup-now").listeners.click[0]();
assert.ok(text(byId("tg-msg")).includes("agentsmith-backup-"));

// Clearing the token asks for the admin password via confirmPassword.
const clearPending = byId("tg-token-clear").listeners.click[0]();
const dlg = byId("confirm-password");
assert.ok(dlg, "confirm-password dialog should open");
pwInput().value = "wrong";
await byTag(dlg, "form").listeners.submit[0]({ preventDefault() {} });
assert.ok(text(dlg).includes("Wrong admin password"));
pwInput().value = "right";
await byTag(dlg, "form").listeners.submit[0]({ preventDefault() {} });
await clearPending;
assert.ok(text(byId("tg-token-status")).includes("No bot token saved"));
assert.equal(byId("tg-token-clear").disabled, true);

// Standalone telegramCard(ctx, st) with demo_disabled renders disabled state cleanly.
document.body.replaceChildren();
const demoCard = telegramCard(ctx, { github_app: { state: "demo_disabled" } });
document.body.appendChild(demoCard);
assert.ok(text(demoCard).includes("Demo mode: Telegram notifications are disabled."));
assert.equal(byId("tg-save").disabled, true);
assert.equal(byId("tg-test").disabled, true);
assert.equal(byId("tg-backup-now").disabled, true);
assert.equal(byId("tg-backup-enabled").disabled, true);
assert.equal(byId("tg-backup-hour").disabled, true);
console.log("OK");
`)
	if !strings.Contains(out, "OK") {
		t.Fatalf("unexpected output: %q", out)
	}
}
