package runnerapi

// Ticket grants bootstrap and completion access for one launch request.
type Ticket struct {
	Job   string `json:"job"`
	Value string `json:"ticket"`
}

type Start struct {
	Ticket
	CallbackURL string `json:"callback_url"`
}

type Completion struct {
	Ticket
	Result string `json:"result"`
}
