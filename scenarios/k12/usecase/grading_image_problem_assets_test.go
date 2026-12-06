package usecase

import (
	"encoding/base64"
	"testing"

	"github.com/hexagon-codes/hexclaw/scenarios/k12"
	"github.com/hexagon-codes/hexclaw/skill"
)

func TestImageProblemAssetIdentityUsesCurrentPixelsAndQuestion(t *testing.T) {
	q := RecognizedQuestion{PageAssetID: "current-page", SourceRegion: &k12.SourcePixelRegion{Width: 20, Height: 20},
		ConfirmedVersion: 1, InputDigest: "frozen-input", ImageSourceContext: &k12.RecognitionImageSourceContextV1{
			SourceComparisonPolicy: k12.RecognitionImageSourceComparisonPolicyV3}}
	req := GradeRequest{Subject: "数学", Grade: "六年级上", Problem: "如图，求阴影面积。"}
	image := skill.InputImage{ID: "temporary-id", MIME: "image/png", Data: base64.StdEncoding.EncodeToString([]byte("trusted-source-pixels"))}
	identity := func(q RecognizedQuestion, req GradeRequest, image skill.InputImage, instruction, owner string) string {
		t.Helper()
		ctx := skill.WithInputInstruction(skill.WithInputImages(t.Context(), []skill.InputImage{image}), instruction)
		facts, ok := gradingImageProblemAssetFacts(ctx, q, req)
		if !ok {
			t.Fatal("complete source was not eligible")
		}
		id, err := facts.ExactIdentity(owner)
		if err != nil {
			t.Fatal(err)
		}
		return id.Key
	}
	base := identity(q, req, image, "求面积", "owner")
	image.ID = "new-page-id"
	q.PageAssetID = "new-page-id"
	req.StudentAnswer = "another student answer"
	if identity(q, req, image, "求面积", "owner") != base {
		t.Fatal("transient IDs or student grading entered reference identity")
	}
	for _, tc := range []struct {
		name               string
		mutate             func(*GradeRequest, *skill.InputImage)
		instruction, owner string
	}{
		{"pixels", func(_ *GradeRequest, i *skill.InputImage) {
			i.Data = base64.StdEncoding.EncodeToString([]byte("different-diagram"))
		}, "求面积", "owner"},
		{"number", func(r *GradeRequest, _ *skill.InputImage) { r.Problem = "如图，半径6厘米，求阴影面积。" }, "求面积", "owner"},
		{"unit", func(r *GradeRequest, _ *skill.InputImage) { r.Problem = "如图，半径5米，求阴影面积。" }, "求面积", "owner"},
		{"scope", func(*GradeRequest, *skill.InputImage) {}, "求周长", "owner"},
		{"owner", func(*GradeRequest, *skill.InputImage) {}, "求面积", "other"},
		{"grade", func(r *GradeRequest, _ *skill.InputImage) { r.Grade = "五年级上" }, "求面积", "owner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, i := req, image
			tc.mutate(&r, &i)
			if identity(q, r, i, tc.instruction, tc.owner) == base {
				t.Fatal("changed answer facts reused old identity")
			}
		})
	}
	ctx := skill.WithInputImages(t.Context(), []skill.InputImage{image})
	for _, tc := range []struct {
		name   string
		mutate func(*RecognizedQuestion, *GradeRequest)
	}{
		{"legacy", func(q *RecognizedQuestion, _ *GradeRequest) {
			copy := *q.ImageSourceContext
			copy.SourceComparisonPolicy = k12.RecognitionImageSourceComparisonPolicyV2
			q.ImageSourceContext = &copy
		}},
		{"labels", func(_ *RecognizedQuestion, r *GradeRequest) { r.Problem = "5\n5" }},
		{"unconfirmed", func(q *RecognizedQuestion, _ *GradeRequest) { q.ConfirmationRequired = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := q, req
			tc.mutate(&a, &b)
			if _, ok := gradingImageProblemAssetFacts(ctx, a, b); ok {
				t.Fatal("incomplete source became reusable")
			}
		})
	}
	if _, ok := gradingImageProblemAssetFacts(t.Context(), q, req); ok {
		t.Fatal("missing source became text-only asset")
	}
	shared := skill.InputImage{MIME: "image/png", Data: base64.StdEncoding.EncodeToString([]byte("shared-diagram"))}
	facts, ok := gradingImageProblemAssetFacts(skill.WithInputImages(t.Context(), []skill.InputImage{image, shared}), q, req)
	if !ok || len(facts.Objects) != 2 {
		t.Fatal("shared source omitted")
	}
	full, _ := facts.ExactIdentity("owner")
	first, _ := gradingImageProblemAssetFacts(ctx, q, req)
	partial, _ := first.ExactIdentity("owner")
	if full.Key == partial.Key {
		t.Fatal("shared material not included in identity")
	}
}
