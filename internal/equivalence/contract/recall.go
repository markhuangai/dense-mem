package contract

type RecallReadInput struct {
	SpaceID     string
	EvidenceIDs []string
}

type RecallEvidenceGroup struct {
	ID      string
	Members []string
}

type RecallOrganization struct {
	Groups      []RecallEvidenceGroup
	Degradation string
}
