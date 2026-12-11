// Fixed operator words; never display agent-supplied reason text.
export const ADMISSION_WORDS = {
  "admin_pipe_taken": "Runner orders paused: the admin control pipe is taken by another process",
  "runners_pipe_taken": "Runner orders paused: the runners control pipe is taken by another process",
  "install_state_unknown": "Runner orders paused: the managed runner installation state is unknown",
  "teardown_in_progress": "Runner orders paused: managed runners are being removed",
  "enable_pending": "Runner orders paused: enabling managed runners is not complete",
  "managed_disabled": "Runner orders paused: managed runners are disabled on this machine",
  "host_unavailable": "Runner orders paused: the runner host is unavailable",
  "observed_runner_present": "Runner orders paused: remove observed runners before enabling managed runners",
  "observed_runner_exposed": "Runner orders paused: an observed runner is exposed to managed jobs",
  "discovery_incomplete": "Runner orders paused: runner discovery is incomplete"
};
export function admissionWords(code) { return Object.hasOwn(ADMISSION_WORDS, code) ? ADMISSION_WORDS[code] : "Runner orders paused on this machine"; }
