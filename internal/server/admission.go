package server

import (
	"encoding/json"

	"github.com/agent-grid/agentsmith/web"
)

type admissionWord struct {
	Short string `json:"short"`
	Full  string `json:"full"`
}

// Browser refusals and HTTP conflicts read the same embedded fixed table.
var admissionWordTable = func() map[string]admissionWord {
	raw, err := web.Static.ReadFile("static/js/admission_words.json")
	if err != nil {
		panic(err)
	}
	var words map[string]admissionWord
	if err := json.Unmarshal(raw, &words); err != nil {
		panic(err)
	}
	return words
}()

func admissionWords(code string) string {
	if words, ok := admissionWordTable[code]; ok {
		return words.Full
	}
	return "Runner orders paused on this machine"
}
