/*
Copyright 2022 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package imagepromoter

//go:generate go run github.com/maxbrunsfeld/counterfeiter/v6 -generate

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/sirupsen/logrus"

	impl "sigs.k8s.io/promo-tools/v4/internal/promoter/image"
	"sigs.k8s.io/promo-tools/v4/promoter/image/auth"
	"sigs.k8s.io/promo-tools/v4/promoter/image/checkresults"
	options "sigs.k8s.io/promo-tools/v4/promoter/image/options"
	"sigs.k8s.io/promo-tools/v4/promoter/image/pipeline"
	"sigs.k8s.io/promo-tools/v4/promoter/image/promotion"
	"sigs.k8s.io/promo-tools/v4/promoter/image/provenance"
	"sigs.k8s.io/promo-tools/v4/promoter/image/ratelimit"
	"sigs.k8s.io/promo-tools/v4/promoter/image/registry"
	"sigs.k8s.io/promo-tools/v4/promoter/image/schema"
	"sigs.k8s.io/promo-tools/v4/promoter/image/vuln"
	"sigs.k8s.io/promo-tools/v4/types/image"
)

var AllowedOutputFormats = []string{
	"csv",
	"yaml",
}

type Promoter struct {
	Options             *options.Options
	impl                promoterImplementation
	provenanceVerifier  provenance.Verifier
	provenanceGenerator provenance.Generator
	discoverer          provenance.Discoverer

	// discoveries are the attestations discovered in the last promotion
	// run, by source reference, including those of the images the repair
	// phase evaluated again.
	discoveries map[string]*provenance.Discovery

	// provenance is what the provenance phase of the last promotion run
	// concluded, by source reference, and what the repair phase concluded
	// for the images it evaluated again.
	provenance map[string]*provenance.ImageProvenance

	// stagingSignatures are the staging signature results of the last
	// promotion run.
	stagingSignatures promotion.StagingSignatures
}

func New(opts *options.Options) *Promoter {
	// All pipeline phases run sequentially, so a single rate limiter
	// with the full budget is sufficient.
	rt := ratelimit.NewRoundTripper(ratelimit.MaxEvents)

	di := impl.NewDefaultPromoterImplementation(opts)
	di.SetTransport(rt)
	di.SetRegistryProvider(registry.NewCraneProvider(
		registry.WithTransport(rt),
	))
	di.SetIdentityTokenProvider(&auth.GCPIdentityTokenProvider{})
	di.SetVulnScanner(&vuln.GrafeasScanner{FixableOnly: true})

	p := &Promoter{
		Options: opts,
		impl:    di,
		provenanceVerifier: &provenance.CosignVerifier{
			CertIdentity:         opts.SignCheckIdentity,
			CertIdentityRegexp:   opts.SignCheckIdentityRegexp,
			CertOidcIssuer:       opts.SignCheckIssuer,
			CertOidcIssuerRegexp: opts.SignCheckIssuerRegexp,
			Transport:            rt,
		},
		provenanceGenerator: &provenance.PromotionGenerator{},
		discoverer:          &provenance.OCIDiscoverer{Transport: rt},
	}

	return p
}

func (p *Promoter) SetImplementation(pi promoterImplementation) {
	p.impl = pi
}

// SetProvenanceVerifier sets the provenance verifier used during promotion.
func (p *Promoter) SetProvenanceVerifier(v provenance.Verifier) {
	p.provenanceVerifier = v
}

// SetProvenanceGenerator sets the provenance generator used during attestation.
func (p *Promoter) SetProvenanceGenerator(g provenance.Generator) {
	p.provenanceGenerator = g
}

//counterfeiter:generate . promoterImplementation

// promoterImplementation handles all the functionality in the promoter
// modes of operation.
type promoterImplementation interface {
	// General methods common to all modes of the promoter
	ValidateOptions(*options.Options) error

	// Methods for promotion mode:
	ParseManifests(*options.Options) ([]schema.Manifest, error)
	GetPromotionEdges(context.Context, *options.Options, []schema.Manifest) (map[promotion.Edge]any, error)
	PromoteImages(context.Context, *options.Options, map[promotion.Edge]any) error

	// Methods for snapshot mode:
	GetSnapshotSourceRegistry(*options.Options) (*registry.Context, error)
	GetSnapshotManifests(*options.Options) ([]schema.Manifest, error)
	AppendManifestToSnapshot(*options.Options, []schema.Manifest) ([]schema.Manifest, error)
	GetRegistryImageInventory(context.Context, *options.Options, []schema.Manifest) (registry.RegInvImage, error)
	Snapshot(*options.Options, registry.RegInvImage) error

	// Methods for image vulnerability scans:
	ScanEdges(context.Context, *options.Options, map[promotion.Edge]any) error

	// Methods for image signing
	PrewarmTUFCache(context.Context) error
	ValidateStagingSignatures(
		context.Context, *options.Options, map[promotion.Edge]any,
		map[string]*provenance.Discovery, map[string]*provenance.ImageProvenance,
	) (promotion.StagingSignatures, error)
	SignImages(*options.Options, map[promotion.Edge]any) error
	WriteProvenanceAttestations(context.Context, *options.Options, []schema.Manifest, map[promotion.Edge]any, provenance.Generator) error
	CarryAttestations(context.Context, *options.Options, map[promotion.Edge]any, map[string]*provenance.ImageProvenance) error
	WriteVerificationSummaries(context.Context, *options.Options, []schema.Manifest, map[promotion.Edge]any, map[string]*provenance.Discovery, map[string]*provenance.ImageProvenance) error
	FindAttestationRepairs(context.Context, *options.Options, map[promotion.Edge]any) (map[promotion.Edge]any, error)
	FindPromotionRecordRepairs(context.Context, *options.Options, map[promotion.Edge]any) (map[promotion.Edge]any, error)

	// Methods for checking signatures and attestations
	GetLatestImages(context.Context, *options.Options) ([]checkresults.Image, error)
	GetSignatureStatus(context.Context, *options.Options, []checkresults.Image) (checkresults.Results, error)
	FixMissingSignatures(context.Context, *options.Options, checkresults.Results) error
	FixMissingAttestations(context.Context, *options.Options, checkresults.Results, provenance.Generator) error

	// Utility functions
	PrintVersion()
	PrintSecDisclaimer()
}

// PromoteImages is the main method for image promotion.
// It runs by taking all its parameters from a set of options.
func (p *Promoter) PromoteImages(ctx context.Context, opts *options.Options) error {
	// Shared state between pipeline phases, captured by closures.
	var (
		mfests         []schema.Manifest
		promotionEdges map[promotion.Edge]any
	)

	// Results of a previous run don't describe this one.
	p.discoveries = nil
	p.provenance = nil
	p.stagingSignatures = nil

	pipe := pipeline.New()

	// Setup phase: validate and prewarm caches.
	pipe.AddPhase(pipeline.NewPhase("setup", func(ctx context.Context) error {
		if err := p.impl.ValidateOptions(opts); err != nil {
			return fmt.Errorf("validating options: %w", err)
		}

		if err := p.impl.PrewarmTUFCache(ctx); err != nil {
			return fmt.Errorf("prewarming TUF cache: %w", err)
		}

		return nil
	}))

	// Plan phase: parse manifests and compute edges.
	pipe.AddPhase(pipeline.NewPhase("plan", func(ctx context.Context) error {
		var err error

		mfests, err = p.impl.ParseManifests(opts)
		if err != nil {
			return fmt.Errorf("parsing manifests: %w", err)
		}

		if len(mfests) == 0 {
			logrus.Info("No manifests to process, nothing to promote")

			return pipeline.ErrStopPipeline
		}

		p.impl.PrintVersion()

		promotionEdges, err = p.impl.GetPromotionEdges(ctx, opts, mfests)
		if err != nil {
			return fmt.Errorf("computing promotion edges: %w", err)
		}

		if opts.ParseOnly {
			logrus.Info("Manifests parsed, exiting as ParseOnly is set")

			return pipeline.ErrStopPipeline
		}

		return nil
	}))

	// Provenance phase: verify image provenance (verify-if-present).
	pipe.AddPhase(pipeline.NewPhase("provenance", func(ctx context.Context) error {
		p.discoveries = p.discoverStagingImages(ctx, promotionEdges)

		return p.checkProvenance(ctx, mfests, promotionEdges)
	}))

	// Validate phase: check staging signatures.
	pipe.AddPhase(pipeline.NewPhase("validate", func(ctx context.Context) error {
		// The results are kept when a signature is invalid, too.
		signatures, err := p.impl.ValidateStagingSignatures(
			ctx, opts, promotionEdges, p.discoveries, p.provenance,
		)
		p.stagingSignatures = signatures

		if err != nil {
			return fmt.Errorf("checking signatures in staging images: %w", err)
		}

		if !opts.Confirm {
			logrus.Info("Dry run complete, exiting before promotion")

			return pipeline.ErrStopPipeline
		}

		return nil
	}))

	// Promote phase: copy images.
	pipe.AddPhase(pipeline.NewPhase("promote", func(ctx context.Context) error {
		if err := p.impl.PromoteImages(ctx, opts, promotionEdges); err != nil {
			return fmt.Errorf("running promotion: %w", err)
		}

		return nil
	}))

	// Sign phase: sign promoted images (primary registry only).
	pipe.AddPhase(pipeline.NewPhase("sign", func(_ context.Context) error {
		if err := p.impl.SignImages(opts, promotionEdges); err != nil {
			return fmt.Errorf("signing images: %w", err)
		}

		return nil
	}))

	// Attest phase: generate and push provenance attestations, carry the
	// accepted staging attestations and write the verification summaries.
	// The promoted images are not promotion candidates in later runs, so
	// one failing does not skip the others.
	pipe.AddPhase(pipeline.NewPhase("attest", func(ctx context.Context) error {
		var errs []error

		if err := p.impl.WriteProvenanceAttestations(ctx, opts, mfests, promotionEdges, p.provenanceGenerator); err != nil {
			errs = append(errs, fmt.Errorf("writing provenance attestations: %w", err))
		}

		if err := p.impl.CarryAttestations(ctx, opts, promotionEdges, p.provenance); err != nil {
			errs = append(errs, fmt.Errorf("carrying staging attestations: %w", err))
		}

		if err := p.impl.WriteVerificationSummaries(
			ctx, opts, mfests, promotionEdges, p.discoveries, p.provenance,
		); err != nil {
			errs = append(errs, fmt.Errorf("writing verification summaries: %w", err))
		}

		return errors.Join(errs...)
	}))

	// Repair phase: write what the attest phase of an earlier run failed
	// to: the promotion attestations of promoted images and, for those
	// with a provenance policy, the carried attestations and the
	// verification summaries. The promotion succeeded and later runs
	// retry, so a failed repair only warns.
	pipe.AddPhase(pipeline.NewPhase("repair", func(ctx context.Context) error {
		if err := p.repairPromotionRecords(ctx, opts, mfests, promotionEdges); err != nil {
			logrus.Warnf("Repairing promotion attestations: %v", err)
		}

		if err := p.repairAttestations(ctx, opts, mfests, promotionEdges); err != nil {
			logrus.Warnf("Repairing attestations: %v", err)
		}

		return nil
	}))

	if err := pipe.Run(ctx); err != nil {
		return fmt.Errorf("running promotion pipeline: %w", err)
	}

	return nil
}

// Snapshot runs the steps to output a representation in json or yaml of a registry.
func (p *Promoter) Snapshot(ctx context.Context, opts *options.Options) error {
	if err := p.impl.ValidateOptions(opts); err != nil {
		return fmt.Errorf("validating options: %w", err)
	}

	p.impl.PrintVersion()

	mfests, err := p.impl.GetSnapshotManifests(opts)
	if err != nil {
		return fmt.Errorf("getting snapshot manifests: %w", err)
	}

	mfests, err = p.impl.AppendManifestToSnapshot(opts, mfests)
	if err != nil {
		return fmt.Errorf("adding the specified manifest to the snapshot context: %w", err)
	}

	rii, err := p.impl.GetRegistryImageInventory(ctx, opts, mfests)
	if err != nil {
		return fmt.Errorf("getting registry image inventory: %w", err)
	}

	if err := p.impl.Snapshot(opts, rii); err != nil {
		return fmt.Errorf("generating snapshot: %w", err)
	}

	return nil
}

// SecurityScan runs just like an image promotion, but instead of
// actually copying the new detected images, it will run a vulnerability
// scan on them.
func (p *Promoter) SecurityScan(ctx context.Context, opts *options.Options) error {
	if err := p.impl.ValidateOptions(opts); err != nil {
		return fmt.Errorf("validating options: %w", err)
	}

	mfests, err := p.impl.ParseManifests(opts)
	if err != nil {
		return fmt.Errorf("parsing manifests: %w", err)
	}

	p.impl.PrintVersion()
	p.impl.PrintSecDisclaimer()

	promotionEdges, err := p.impl.GetPromotionEdges(ctx, opts, mfests)
	if err != nil {
		return fmt.Errorf("filtering edges: %w", err)
	}

	// TODO: Let's rethink this option
	if opts.ParseOnly {
		logrus.Info("Manifests parsed, exiting as ParseOnly is set")

		return nil
	}

	if !opts.Confirm {
		logrus.Info("Dry run complete, exiting before vulnerability scan")

		return nil
	}

	if err := p.impl.ScanEdges(ctx, opts, promotionEdges); err != nil {
		return fmt.Errorf("running vulnerability scan: %w", err)
	}

	return nil
}

// CheckSignatures checks the signatures and promotion attestations of
// promoted images on the canonical registry. When opts.SignCheckFix is set,
// it signs and attests the images missing them. It fails when problems are
// found and not repaired.
func (p *Promoter) CheckSignatures(ctx context.Context, opts *options.Options) error {
	if err := opts.ValidateSignCheck(); err != nil {
		return fmt.Errorf("validating options: %w", err)
	}

	logrus.Info("Fetching latest promoted images")

	images, err := p.impl.GetLatestImages(ctx, opts)
	if err != nil {
		return fmt.Errorf("getting latest promoted images: %w", err)
	}

	logrus.Info("Checking signatures and attestations")

	results, err := p.impl.GetSignatureStatus(ctx, opts, images)
	if err != nil {
		return fmt.Errorf("checking signature status in images: %w", err)
	}

	problems := results.Problems()
	if len(problems) == 0 {
		logrus.Info("Signature consistency OK!")

		return nil
	}

	unsigned, unattested := len(problems.Unsigned()), len(problems.Unattested())

	if !opts.SignCheckFix {
		return fmt.Errorf(
			"found %d unsigned and %d unattested images, run with --confirm to repair them",
			unsigned, unattested,
		)
	}

	logrus.Infof("Repairing %d unsigned and %d unattested images", unsigned, unattested)

	if err := errors.Join(
		p.impl.FixMissingSignatures(ctx, opts, problems),
		p.impl.FixMissingAttestations(ctx, opts, problems, p.provenanceGenerator),
	); err != nil {
		return fmt.Errorf("repairing images: %w", err)
	}

	logrus.Info("Checking repaired images")

	results, err = p.impl.GetSignatureStatus(ctx, opts, problems.Images())
	if err != nil {
		return fmt.Errorf("checking signature status in repaired images: %w", err)
	}

	if remaining := results.Problems(); len(remaining) > 0 {
		return fmt.Errorf(
			"%d unsigned and %d unattested images remain after the repair",
			len(remaining.Unsigned()), len(remaining.Unattested()),
		)
	}

	logrus.Info("All images repaired")

	return nil
}

// checkProvenance checks every source image against the provenance policies
// that apply to it, and verifies the images without a require policy if
// attestations are present.
func (p *Promoter) checkProvenance(
	ctx context.Context, mfests []schema.Manifest, edges map[promotion.Edge]any,
) error {
	verifier := p.provenanceVerifier
	if verifier == nil {
		return errors.New("provenance verifier not configured")
	}

	refPolicies, err := sourcePolicies(mfests, edges)
	if err != nil {
		return err
	}

	checker := &provenance.PolicyChecker{}
	p.provenance = make(map[string]*provenance.ImageProvenance, len(refPolicies))

	// Every image is checked, so that all violations are reported at once.
	var errs []error

	for _, ref := range slices.Sorted(maps.Keys(refPolicies)) {
		if err := p.checkImageProvenance(ctx, checker, verifier, ref, refPolicies[ref]); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

// sourcePolicies returns the distinct enabled provenance policies that
// apply to the source reference of every edge. Edges repeat the same
// source digest once per destination region and tag, and manifests can
// share images. Equal policies count once unless they require different
// levels for the image.
func sourcePolicies(
	mfests []schema.Manifest, edges map[promotion.Edge]any,
) (map[string][]schema.AppliedProvenancePolicy, error) {
	policies, err := schema.ProvenancePolicies(mfests)
	if err != nil {
		return nil, fmt.Errorf("reading provenance policies: %w", err)
	}

	refPolicies := make(map[string][]schema.AppliedProvenancePolicy, len(edges))

	for edge := range edges {
		ref := edge.SrcReference()
		if ref == "" {
			continue
		}

		applicable := schema.ApplicableProvenancePolicies(policies, edge.SrcRegistry.Name, edge.SrcImageTag.Name)

		if _, ok := refPolicies[ref]; !ok {
			refPolicies[ref] = nil

			if len(applicable) == 0 {
				logExcludedPolicies(policies, &edge)
			}
		}

		for _, applied := range applicable {
			if !slices.ContainsFunc(refPolicies[ref], func(other schema.AppliedProvenancePolicy) bool {
				return other.Policy.Equal(applied.Policy) &&
					other.Policy.RequiredLevel(other.Image) == applied.Policy.RequiredLevel(applied.Image)
			}) {
				refPolicies[ref] = append(refPolicies[ref], applied)
			}
		}
	}

	return refPolicies, nil
}

// logExcludedPolicies logs the provenance policies whose images leave out
// the source image of the edge, to which no policy applies, as a warning for
// a policy in require mode, since a too narrow pattern exempts images
// without failing anything.
func logExcludedPolicies(policies map[image.Registry]*provenance.Policy, edge *promotion.Edge) {
	for _, src := range schema.ExcludedProvenancePolicies(policies, edge.SrcRegistry.Name, edge.SrcImageTag.Name) {
		logf := logrus.Infof
		if policies[src].Mode == provenance.PolicyModeRequire {
			logf = logrus.Warnf
		}

		logf("The images of the provenance policy of %s leave out %s, which no provenance policy applies to", src, edge.SrcReference())
	}
}

// checkImageProvenance checks one source image against every policy that
// applies to it. Only require mode replaces the verify-if-present check,
// so that trying a policy in warn mode does not weaken the promotion.
func (p *Promoter) checkImageProvenance(
	ctx context.Context,
	checker *provenance.PolicyChecker,
	verifier provenance.Verifier,
	ref string,
	policies []schema.AppliedProvenancePolicy,
) error {
	if len(policies) == 0 {
		// Logs that no policy applies.
		if _, err := checker.Check(ctx, ref, nil, "", p.discoveries[ref]); err != nil {
			return fmt.Errorf("checking provenance policy: %w", err)
		}
	}

	verify := len(policies) == 0
	outcome := &provenance.ImageProvenance{}
	p.provenance[ref] = outcome

	for _, applied := range policies {
		result, err := checker.Check(ctx, ref, applied.Policy, applied.Image, p.discoveries[ref])
		if result != nil {
			outcome.Policies = append(outcome.Policies, applied.Policy)
			outcome.Results = append(outcome.Results, result)
		}

		if err != nil {
			return fmt.Errorf("checking provenance policy: %w", err)
		}

		if applied.Policy.Mode != provenance.PolicyModeRequire {
			verify = true
		}
	}

	if !verify {
		return nil
	}

	result, err := verifier.Verify(ctx, ref)
	if err != nil {
		return fmt.Errorf("verifying provenance for %s: %w", ref, err)
	}

	if !result.Verified {
		return fmt.Errorf("provenance verification failed for %s: %v", ref, result.Errors)
	}

	return nil
}
