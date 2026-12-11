// Shared fixed operator words; never display agent-supplied text.
import words from "./admission_words.json" with { type: "json" };
export const ADMISSION_WORDS = words;
export function admissionWords(code, form = 'full') { return Object.hasOwn(words, code) ? words[code][form] : "Runner orders paused on this machine"; }

export function mockAdmission() { const code = new URLSearchParams(location.search).get("admission"); return Object.hasOwn(words, code) ? code : ""; }
