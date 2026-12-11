package web

import (
	"strings"
	"testing"
)

func TestAdmissionFixedWords(t *testing.T) {
	got := runJS(t, `const a=await import("./js/admission.js");
const c=await import("./js/consent.js");
const f=await import("./js/fleetflow.js");
for(const [reason,words] of Object.entries(a.ADMISSION_WORDS)) {
 const o={state:'closed',admission_closed:reason,allow_command:'sudo agentsmith agent provision allow acme/web'};
 if(c.ordersShort(o)!==words || c.ordersWords(o)!==words || c.ordersSentence(o)!==words || c.ordersHelp(o).length || f.reasonText({reason})!==words) throw Error(reason);
}
if(c.ordersWords({state:'closed',admission_closed:'<script>'}).includes('<script>')) throw Error('unknown rendered');
console.log('all admission states use fixed words'); process.exit(0);`)
	if !strings.Contains(got, "all admission states use fixed words") {
		t.Fatal(got)
	}
}
