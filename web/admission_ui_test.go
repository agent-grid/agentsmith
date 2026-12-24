package web

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAdmissionFixedWords(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dom := filepath.Join(dir, "dom.mjs")
	if err := os.WriteFile(dom, []byte(fakeDOM), 0600); err != nil {
		t.Fatal(err)
	}
	got := runJS(t, `await import("`+filepath.ToSlash(dom)+`"); const a=await import("./js/admission.js");
const c=await import("./js/consent.js");
const f=await import("./js/fleetflow.js");
for(const [reason,words] of Object.entries(a.ADMISSION_WORDS)) {
 const o={state:'unsupported',admission_closed:reason,allow_command:'sudo agentsmith agent provision allow acme/web'};
 if(c.ordersShort(o)!==words.short || c.ordersWords(o)!==words.full || c.ordersSentence(o)!==words.full || c.ordersHelp(o).length || f.reasonText({reason})!==words.full) throw Error(reason);
}
if(c.ordersWords({state:'unsupported',admission_closed:'<script>'}).includes('<script>')) throw Error('unknown rendered');
if(a.admissionWords('constructor') !== 'Runner orders paused on this machine') throw Error('prototype key');
for(const code of Object.keys(a.ADMISSION_WORDS)) {
 location.search='?admission='+code; if(a.mockAdmission()!==code) throw Error('mock '+code);
 const o={admission_closed:code,degraded:['admin_pipe_taken']};
 if(['admin_pipe_taken','runners_pipe_taken'].includes(code) && c.degradedWords(o).includes('taken')) throw Error('duplicate cause');
}
location.search='?admission=constructor'; if(a.mockAdmission()) throw Error('unknown mock');
console.log('all admission states use fixed words'); process.exit(0);`)
	if !strings.Contains(got, "all admission states use fixed words") {
		t.Fatal(got)
	}
}
