package service

import "time"

// WikiIngestTaskTimeout bounds ONE wiki:ingest asynq attempt. Exported so the
// container recovery path arms its recreated triggers with the same budget as
// the enqueue paths.
const WikiIngestTaskTimeout = 4 * time.Hour

// WikiStagePolicy is a snapshot of the per-deployment tuning knobs for the
// wiki ingest pipeline: the per-stage work budgets, the stage-boundary handoff
// switch, directory-planning parallelism and the Pass 0 degradation threshold.
//
// NewWikiIngestService reads the environment once through
// NewWikiStagePolicyFromEnv, so a running process keeps one consistent view of
// its configuration. A nil policy (services assembled as struct literals in
// tests) falls back to reading the environment per call, which is the
// historical behaviour.
type WikiStagePolicy struct {
	MapTimeout          time.Duration
	TaxonomyTimeout     time.Duration
	ReduceTimeout       time.Duration
	Handoff             bool
	TaxonomyParallel    int
	MapDegradeFailRatio float64
}

// NewWikiStagePolicyFromEnv snapshots the current environment into a policy.
func NewWikiStagePolicyFromEnv() *WikiStagePolicy {
	return &WikiStagePolicy{
		MapTimeout:          WikiStageTimeout(wikiStageMapTimeoutEnv),
		TaxonomyTimeout:     WikiStageTimeout(wikiStageTaxonomyTimeoutEnv),
		ReduceTimeout:       WikiStageTimeout(wikiStageReduceTimeoutEnv),
		Handoff:             wikiStageHandoffEnabled(),
		TaxonomyParallel:    wikiTaxonomyParallel(),
		MapDegradeFailRatio: wikiMapDegradeFailRatio(),
	}
}

func (p *WikiStagePolicy) mapTimeout() time.Duration {
	if p != nil && p.MapTimeout > 0 {
		return p.MapTimeout
	}
	return WikiStageTimeout(wikiStageMapTimeoutEnv)
}

func (p *WikiStagePolicy) taxonomyTimeout() time.Duration {
	if p != nil && p.TaxonomyTimeout > 0 {
		return p.TaxonomyTimeout
	}
	return WikiStageTimeout(wikiStageTaxonomyTimeoutEnv)
}

func (p *WikiStagePolicy) reduceTimeout() time.Duration {
	if p != nil && p.ReduceTimeout > 0 {
		return p.ReduceTimeout
	}
	return WikiStageTimeout(wikiStageReduceTimeoutEnv)
}

func (p *WikiStagePolicy) handoffEnabled() bool {
	if p != nil {
		return p.Handoff
	}
	return wikiStageHandoffEnabled()
}

func (p *WikiStagePolicy) taxonomyParallelLimit() int {
	if p != nil && p.TaxonomyParallel > 0 {
		return p.TaxonomyParallel
	}
	return wikiTaxonomyParallel()
}

func (p *WikiStagePolicy) mapDegradeFailRatio() float64 {
	if p != nil {
		return p.MapDegradeFailRatio
	}
	return wikiMapDegradeFailRatio()
}

// Service-level accessors keep the call sites free of nil checks: a service
// built without NewWikiIngestService still resolves its policy from the
// environment, exactly as before the policy existed.
func (s *wikiIngestService) stageMapTimeout() time.Duration {
	return s.stagePolicy.mapTimeout()
}

func (s *wikiIngestService) stageTaxonomyTimeout() time.Duration {
	return s.stagePolicy.taxonomyTimeout()
}

func (s *wikiIngestService) stageReduceTimeout() time.Duration {
	return s.stagePolicy.reduceTimeout()
}

func (s *wikiIngestService) stageHandoffEnabled() bool {
	return s.stagePolicy.handoffEnabled()
}

func (s *wikiIngestService) taxonomyParallelLimit() int {
	return s.stagePolicy.taxonomyParallelLimit()
}

func (s *wikiIngestService) mapDegradeFailRatio() float64 {
	return s.stagePolicy.mapDegradeFailRatio()
}
