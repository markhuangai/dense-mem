package topics

import (
	"context"
	"log/slog"
	"slices"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	contract "github.com/markhuangai/dense-mem/internal/topics/contract"
	"golang.org/x/sync/errgroup"
)

// Keys live for one claim and one frozen provider configuration only. References
// such as s0 can identify different Evidence in different neighborhoods.
type comparisonKey [2]contract.SourceDependency

func (p preparedEquivalence) key(pair assessment.Pair) comparisonKey {
	left, right := p.receipt.Sources[p.binding.outcomeIndices[pair.LeftRef]], p.receipt.Sources[p.binding.outcomeIndices[pair.RightRef]]
	if left.ID > right.ID {
		left, right = right, left
	}
	return comparisonKey{left, right}
}

type comparisonResult struct {
	relation string
	err      error
}

// Each pass validates exactly its own allowlist. The second pass proves the
// missing edges of proposed groups. It can never introduce new candidates.
func (s *MaintenanceService) screenEquivalence(ctx context.Context, organizer *Service, claim contract.MaintenanceClaim, items []preparedEquivalence, settings domain.DecisionRuntimeConfig, accounting assessment.AttemptAccounting, decision bool) []error {
	failures := make([]error, len(items))
	known := make(map[comparisonKey]comparisonResult)
	selected := make([][]assessment.Pair, len(items))
	for phase := 0; phase < 2; phase++ {
		pending := make(map[comparisonKey]bool)
		users := map[comparisonKey][]string{}
		jobs := make([]preparedEquivalence, 0, len(items))
		var positions []int
		neighbors, fixed := 0, 0
		kind := "screen"
		if phase == 1 {
			kind = "verify"
			joinScreenedComponents(ctx, organizer, claim, items, settings, known, selected, failures)
		}
		for i, item := range items {
			if failures[i] != nil {
				continue
			}
			members := map[string]bool{item.request.SeedRef: true}
			rebound := phase == 1 && len(selected[i]) == 0 && len(item.request.Pairs) > 0
			if rebound {
				for _, it := range item.request.Items {
					members[it.Ref] = true
				}
			}
			if phase == 1 {
				// If a changed seed leaves an old group, verify its remaining
				// members together before retiring the old membership.
				for _, view := range item.context.Records {
					if view.Group == nil || view.Retired || view.Current {
						continue
					}
					contains := false
					for _, m := range view.Group.Members {
						if m.ID == item.seed.ID {
							contains = true
							break
						}
					}
					if !contains {
						continue
					}
					for _, m := range view.Group.Members {
						for ref, snapshot := range item.binding.sources {
							if snapshot.ID == m.ID {
								members[ref] = true
							}
						}
					}
				}
				for _, pair := range selected[i] {
					relation := pair.RequiredRelation
					if relation == "" {
						relation = known[item.key(pair)].relation
					}
					if relation == "equivalent" {
						members[pair.LeftRef], members[pair.RightRef] = true, true
					}
				}
			}
			if phase == 1 {
				for changed := true; changed; {
					changed = false
					for _, pair := range item.request.Pairs {
						if members[pair.LeftRef] == members[pair.RightRef] {
							continue
						}
						if pair.RequiredRelation == "equivalent" || pair.RequiredRelation == "" && known[item.key(pair)].relation == "equivalent" {
							members[pair.LeftRef], members[pair.RightRef] = true, true
							changed = true
						}
					}
				}
			}
			neighbors += len(item.request.Items) - 1
			job := item
			job.request.Proposal = true
			job.request.Pairs = []assessment.Pair{}
			if phase == 1 {
				job.request.RequestID = uuid.NewString()
				job.request.Items = nil
				for _, it := range item.request.Items {
					if members[it.Ref] {
						job.request.Items = append(job.request.Items, it)
					}
				}
			}
			for _, pair := range item.request.Pairs {
				incident := pair.LeftRef == item.request.SeedRef || pair.RightRef == item.request.SeedRef
				if phase == 0 && !incident || phase == 1 && (incident && !rebound || !members[pair.LeftRef] || !members[pair.RightRef]) {
					continue
				}
				selected[i] = append(selected[i], pair)
				if pair.RequiredRelation != "" {
					fixed++
					continue
				}
				key := item.key(pair)
				users[key] = append(users[key], item.seed.ID)
				if _, ok := known[key]; ok || pending[key] {
					continue
				}
				pending[key] = true
				job.request.Pairs = append(job.request.Pairs, pair)
			}
			if len(job.request.Pairs) > 0 {
				jobs = append(jobs, job)
				positions = append(positions, i)
			}
		}
		if s.deps.Logger != nil {
			s.deps.Logger.Log(ctx, slog.LevelInfo, "topic_equivalence.comparisons", "team_id", claim.TeamID, "run_id", claim.RunID, "batch_id", claim.ID, "phase", kind, "neighbors", neighbors, "fixed_relations", fixed, "verification", phase == 1, "seeds", len(items), "questions", len(pending), "groups", len(jobs))
		}
		if len(jobs) == 0 {
			continue
		}
		for i, job := range jobs {
			for _, pair := range job.request.Pairs {
				for _, id := range users[job.key(pair)] {
					if !slices.Contains(jobs[i].participants, id) {
						jobs[i].participants = append(jobs[i].participants, id)
					}
				}
			}
		}
		answers := make([]assessment.Response, len(jobs))
		errs := make([]error, len(jobs))
		if decision {
			responses, err := s.decideEquivalence(assessment.WithParticipants(ctx, kind), claim, jobs, settings, accounting)
			if err == nil {
				answers = responses
			} else {
				for i := range errs {
					errs[i] = err
				}
			}
		} else {
			var group errgroup.Group
			group.SetLimit(generationWorkers(accounting))
			for i := range jobs {
				group.Go(func() error {
					var attempts []contract.AssessmentAttempt
					answers[i], attempts, errs[i] = organizer.provider.Assess(assessment.WithParticipants(ctx, kind, jobs[i].participants...), jobs[i].request)
					result := &items[positions[i]].receipt.Result
					// Each phase owns a separately numbered assessment. The admission
					// ledger retains both phases. The publication receipt carries the final one.
					result.Attempts = attempts
					return nil
				})
			}
			_ = group.Wait()
		}
		for i, job := range jobs {
			relations := map[string]string{}
			if errs[i] == nil {
				for _, answer := range answers[i].Equivalence {
					relations[answer.Ref] = answer.Relation
				}
			}
			for _, pair := range job.request.Pairs {
				known[job.key(pair)] = comparisonResult{relations[pair.Ref], errs[i]}
			}
		}
		for i, item := range items {
			for _, pair := range selected[i] {
				if pair.RequiredRelation == "" {
					if err := known[item.key(pair)].err; err != nil {
						failures[i] = err
						break
					}
				}
			}
		}
	}
	for i := range items {
		if failures[i] != nil {
			continue
		}
		item := &items[i]
		item.request.Pairs = selected[i]
		item.response = assessment.Response{RequestID: item.request.RequestID, Items: []assessment.Decision{}, Definitions: []assessment.Definition{}, Equivalence: []assessment.Equivalence{}}
		for _, pair := range selected[i] {
			relation := pair.RequiredRelation
			if relation == "" {
				relation = known[item.key(pair)].relation
			}
			item.response.Equivalence = append(item.response.Equivalence, assessment.Equivalence{Ref: pair.Ref, Relation: relation})
		}
		failures[i] = assessment.Validate(item.request, item.response)
	}
	rejectContradictoryComponents(items, failures)
	return failures
}

// A second seed can close a triangle that is absent from the first seed's
// allowlist. Check complete positive components before publishing any subset.
func rejectContradictoryComponents(items []preparedEquivalence, failures []error) {
	edges := comparisonGraph{}
	for _, item := range items {
		for i, answer := range item.response.Equivalence {
			if answer.Relation == "equivalent" {
				edges.connect(item.key(item.request.Pairs[i]))
			}
		}
	}
	edges.visit(items, func(group []contract.SourceDependency, affected []int) {
		valid := len(group) <= contract.MaxOrganizationSources
		for _, node := range group {
			valid = valid && len(edges[node]) == len(group)-1
		}
		for _, i := range affected {
			valid = valid && failures[i] == nil
		}
		if !valid {
			for _, i := range affected {
				if failures[i] == nil {
					failures[i] = contract.ErrInvalid
				}
			}
		}
	})
}

type comparisonGraph map[contract.SourceDependency]map[contract.SourceDependency]bool

func (edges comparisonGraph) connect(key comparisonKey) {
	for j := range 2 {
		if edges[key[j]] == nil {
			edges[key[j]] = map[contract.SourceDependency]bool{}
		}
		edges[key[j]][key[1-j]] = true
	}
}

func (edges comparisonGraph) visit(items []preparedEquivalence, visit func([]contract.SourceDependency, []int)) {
	type source = contract.SourceDependency
	seen := map[source]bool{}
	for start := range edges {
		if seen[start] {
			continue
		}
		group := []source{start}
		seen[start] = true
		for n := 0; n < len(group); n++ {
			for peer := range edges[group[n]] {
				if !seen[peer] {
					seen[peer] = true
					group = append(group, peer)
				}
			}
		}

		members := map[source]bool{}
		for _, node := range group {
			members[node] = true
		}
		var affected []int
		for i, item := range items {
			seed := item.receipt.Sources[item.binding.outcomeIndices[item.request.SeedRef]]
			if members[seed] {
				affected = append(affected, i)
			}
		}
		visit(group, affected)
	}
}

// Two seeds may both match the same peer without ranking each other.
// Rebuild only split components, using their screened members rather than
// loading another neighborhood. Never reuse an answer across a source change.
func joinScreenedComponents(ctx context.Context, organizer *Service, claim contract.MaintenanceClaim, items []preparedEquivalence, settings domain.DecisionRuntimeConfig, known map[comparisonKey]comparisonResult, selected [][]assessment.Pair, failures []error) {
	edges := comparisonGraph{}
	for _, item := range items {
		for _, pair := range item.request.Pairs {
			key := item.key(pair)
			if pair.RequiredRelation == "equivalent" || pair.RequiredRelation == "" && known[key].relation == "equivalent" {
				edges.connect(key)
			}
		}
	}
	edges.visit(items, func(group []contract.SourceDependency, affected []int) {
		if len(affected) == 0 {
			return
		}
		var problem error
		if len(group) > contract.MaxOrganizationSources {
			problem = contract.ErrContextBound
		}
		for _, i := range affected {
			if failures[i] != nil {
				problem = failures[i]
				break
			}
		}
		for _, i := range affected {
			if problem != nil {
				break
			}
			item := items[i]
			if !slices.ContainsFunc(group, func(d contract.SourceDependency) bool { return !slices.Contains(item.receipt.Sources, d) }) {
				continue
			}
			deps := slices.Clone(group)
			// Retain stale memberships that must be considered when the seed moves.
			for _, view := range item.context.Records {
				if view.Group == nil || view.Current || view.Retired || !slices.Contains(view.Group.Members, item.seed) {
					continue
				}
				for _, d := range item.receipt.Sources {
					if slices.Contains(view.Group.Members, d.SourceHandle) && !slices.Contains(deps, d) {
						deps = append(deps, d)
					}
				}
			}
			if len(deps) > contract.MaxOrganizationSources {
				problem = contract.ErrContextBound
				break
			}
			neighborhood := contract.EquivalenceNeighborhood{Seed: item.seed}
			for _, d := range deps {
				neighborhood.Sources = append(neighborhood.Sources, d.SourceHandle)
			}
			fresh, err := prepareDecisionEquivalence(ctx, organizer, claim, neighborhood, settings)
			if err != nil {
				problem = err
				break
			}
			if len(fresh.receipt.Sources) != len(deps) || slices.ContainsFunc(deps, func(d contract.SourceDependency) bool { return !slices.Contains(fresh.receipt.Sources, d) }) {
				problem = contract.ErrSourceStale
				break
			}
			for _, pair := range fresh.request.Pairs {
				if old, ok := known[fresh.key(pair)]; ok && pair.RequiredRelation != "" && pair.RequiredRelation != old.relation {
					problem = contract.ErrSourceStale
					break
				}
			}
			fresh.receipt.Result.Attempts = item.receipt.Result.Attempts
			items[i] = fresh
			selected[i] = nil
		}
		if problem != nil {
			for _, i := range affected {
				if failures[i] == nil {
					failures[i] = problem
				}
			}
		}
	})
}
