package api

// RunnerLabels is the dashboard's inventory of known runner labels and,
// when filtered, the counts of runners matching the project and labels.
type RunnerLabels struct {
	Options   []string                     `json:"options"`
	Matching  RunnerLabelCounts            `json:"matching"`
	ByMachine map[string]RunnerLabelCounts `json:"by_machine"`
}

type RunnerLabelCounts struct {
	Total    int `json:"total"`
	Online   int `json:"online"`
	Busy     int `json:"busy"`
	Reserved int `json:"reserved"`
	Unknown  int `json:"unknown,omitempty"`
}
