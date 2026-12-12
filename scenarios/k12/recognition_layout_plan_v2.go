package k12

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	// RecognitionPlanVersionV1 标识历史全页识别计划。
	// 它有意独立于模型请求策略版本。
	RecognitionPlanVersionV1 = 1
	// RecognitionPlanVersionV2 标识密集页清单与受限布局批次计划。
	RecognitionPlanVersionV2 = 2
	// RecognitionLayoutCompactV1 只用于新计划，空值保持历史识别输出协议。
	RecognitionLayoutCompactV1 = "compact_v1"
	// RecognitionLayoutCompactV2 用批内短引用代替模型抄写持久摘要，旧格式保持可恢复。
	RecognitionLayoutCompactV2 = "compact_v2"
	// RecognitionLayoutCompactV3 保留短引用协议，在新计划中启用冻结前的单轮来源复核。
	RecognitionLayoutCompactV3 = "compact_v3"
	// RecognitionLayoutCompactV4 将首读与复读作为独立来源证据共同冻结。
	RecognitionLayoutCompactV4 = "compact_v4"

	RecognitionLayoutBatchTargetLimitV2 = 4
	recognitionLayoutTargetLimitV2      = 32
	recognitionLayoutUnitOrdinalLimitV2 = 9999
	recognitionLayoutContactPaddingV2   = 8
	recognitionLayoutContactGapV2       = 8
	recognitionLayoutContactHeightV2    = 640
	// 紧凑协议为上下文补边预留像素，避免相同行带因补边拆成更多模型调用。
	recognitionLayoutCompactHeightV1 = 768
)

var ErrRecognitionLayoutPlanInvalid = errors.New("recognition layout plan invalid")

// RecognitionLayoutManifestSuccessV2 是成功紧凑清单物理调用的持久标识。
// 此纯计划器有意不接收结果文本；结果的持久摘要是权威边界。
type RecognitionLayoutManifestSuccessV2 struct {
	InvocationID string `json:"invocation_id"`
	ResultDigest string `json:"result_digest"`
}

// RecognitionLayoutManifestTargetV2 是从模型接收的受限语义输出。
// ManifestRef 仅为响应内引用，校验后即丢弃；持久 TargetID 由服务端派生。
type RecognitionLayoutManifestTargetV2 struct {
	ManifestRef        string            `json:"manifest_ref"`
	ManifestOrder      int               `json:"manifest_order"`
	SourceNumberPath   []string          `json:"source_number_path"`
	DisplayLabel       string            `json:"display_label"`
	SourceSectionPath  []string          `json:"source_section_path,omitempty"`
	SourceSectionLabel string            `json:"source_section_label,omitempty"`
	Region             SourcePixelRegion `json:"region"`
	// 首读作答区域由原始观察投影，模型清单协议不新增字段。
	ObservedAnswerRegion *SourcePixelRegion `json:"-"`
}

type RecognitionLayoutPlanInputV2 struct {
	PageOrientation          *RecognitionPageOrientationV1
	ScopeInput               *RecognitionImageScopeInputV1
	Scope                    *RecognitionImageScopeV1
	InitialReadMode          string
	PagePNG                  []byte
	Manifest                 RecognitionLayoutManifestSuccessV2
	Targets                  []RecognitionLayoutManifestTargetV2
	RecognitionFormat        string
	EnableSourceAdjudication bool
}

// RecognitionLayoutTargetV2 仅包含本地派生的持久事实。
// 源裁剪字节或模型选择的持久标识均不会进入计划。
type RecognitionLayoutTargetV2 struct {
	ManifestOrder      int               `json:"manifest_order,omitempty"`
	TargetID           string            `json:"target_id"`
	SourceNumberPath   []string          `json:"source_number_path"`
	DisplayLabel       string            `json:"display_label"`
	SourceSectionPath  []string          `json:"source_section_path,omitempty"`
	SourceSectionLabel string            `json:"source_section_label,omitempty"`
	Region             SourcePixelRegion `json:"region"`
	CropDigest         string            `json:"crop_digest"`
	// 原始目标与独立核验上下文分别冻结，周边像素不改变题目归属。
	OriginalRegion *SourcePixelRegion `json:"original_region,omitempty"`
	// 并入共享材料前的本题视野，用于批次提示及原图投影。
	ReviewFocusRegion *SourcePixelRegion `json:"review_focus_region,omitempty"`
	// 首读已声明的本题作答区域只用于派生视野，不替代独立识别与判定。
	ObservedAnswerRegion *SourcePixelRegion `json:"observed_answer_region,omitempty"`
	AdjudicationRegion   *SourcePixelRegion `json:"adjudication_region,omitempty"`
	AdjudicationDigest   string             `json:"adjudication_digest,omitempty"`
}

type RecognitionLayoutBatchV2 struct {
	Unit        RecognitionPhysicalUnit `json:"unit"`
	TargetIDs   []string                `json:"target_ids"`
	InputDigest string                  `json:"input_digest"`
}

// RecognitionLayoutPlanV2 可安全持久化：它包含标识、源像素区域和摘要，
// 但绝不包含源图像或裁剪字节。
type RecognitionLayoutPlanV2 struct {
	PageOrientation      *RecognitionPageOrientationV1 `json:"page_orientation,omitempty"`
	ScopeInput           *RecognitionImageScopeInputV1 `json:"scope_input,omitempty"`
	Scope                *RecognitionImageScopeV1      `json:"scope,omitempty"`
	ObservedTargets      []RecognitionLayoutTargetV2   `json:"observed_targets,omitempty"`
	InitialReadMode      string                        `json:"initial_read_mode,omitempty"`
	Version              int                           `json:"version"`
	RecognitionFormat    string                        `json:"recognition_format,omitempty"`
	SourceAdjudication   bool                          `json:"source_adjudication,omitempty"`
	PageDigest           string                        `json:"page_digest"`
	ManifestInvocationID string                        `json:"manifest_invocation_id"`
	ManifestResultDigest string                        `json:"manifest_result_digest"`
	Targets              []RecognitionLayoutTargetV2   `json:"targets"`
	Batches              []RecognitionLayoutBatchV2    `json:"batches"`
	AuthorizedPlanDigest string                        `json:"authorized_plan_digest"`
}

// BuildRecognitionLayoutPlanV2 校验成功的紧凑清单并派生一个不可变精确集合计划。
// 所有顺序和持久标识均在本地生成，因此模型输出顺序和模型提供的标识都不会成为
// 存储标识。
func BuildRecognitionLayoutPlanV2(input RecognitionLayoutPlanInputV2) (RecognitionLayoutPlanV2, error) {
	if input.InitialReadMode != "" && (input.InitialReadMode != RecognitionLayoutManifestWithContentV1 || input.RecognitionFormat != RecognitionLayoutCompactV4) {
		return RecognitionLayoutPlanV2{}, fmt.Errorf("%w: invalid initial read mode", ErrRecognitionLayoutPlanInvalid)
	}
	if input.RecognitionFormat != "" && input.RecognitionFormat != RecognitionLayoutCompactV1 && input.RecognitionFormat != RecognitionLayoutCompactV2 && input.RecognitionFormat != RecognitionLayoutCompactV3 && input.RecognitionFormat != RecognitionLayoutCompactV4 {
		return RecognitionLayoutPlanV2{}, fmt.Errorf("%w: unsupported recognition format", ErrRecognitionLayoutPlanInvalid)
	}
	if err := validateRecognitionLayoutManifestSuccessV2(input.Manifest); err != nil {
		return RecognitionLayoutPlanV2{}, err
	}
	if len(input.Targets) < 1 || len(input.Targets) > recognitionLayoutTargetLimitV2 {
		return RecognitionLayoutPlanV2{}, fmt.Errorf(
			"%w: manifest target count must be 1..%d",
			ErrRecognitionLayoutPlanInvalid,
			recognitionLayoutTargetLimitV2,
		)
	}

	page, err := png.Decode(bytes.NewReader(input.PagePNG))
	if err != nil {
		return RecognitionLayoutPlanV2{}, fmt.Errorf(
			"%w: source is not a decodable PNG: %v",
			ErrRecognitionLayoutPlanInvalid,
			err,
		)
	}
	pageBounds := page.Bounds()
	if pageBounds.Min.X != 0 || pageBounds.Min.Y != 0 || pageBounds.Empty() {
		return RecognitionLayoutPlanV2{}, fmt.Errorf(
			"%w: source PNG has non-canonical bounds",
			ErrRecognitionLayoutPlanInvalid,
		)
	}

	targets := append([]RecognitionLayoutManifestTargetV2(nil), input.Targets...)
	originalByRef := make(map[string]SourcePixelRegion, len(targets))
	for index, target := range targets {
		originalByRef[target.ManifestRef] = target.Region
		if input.InitialReadMode == RecognitionLayoutManifestWithContentV1 && input.ScopeInput != nil && input.ScopeInput.SourceReviewPolicy == RecognitionImageSourceUprightReviewPolicyV3 {
			region := &targets[index].Region
			if region.X >= 0 && region.Y >= 0 && region.X < pageBounds.Dx() && region.Y < pageBounds.Dy() {
				// 模型框可能略过页边；实际裁片只取可见交集，原始观察仍独立冻结。
				region.Width = min(region.Width, pageBounds.Dx()-region.X)
				region.Height = min(region.Height, pageBounds.Dy()-region.Y)
			}
		}
	}
	if targetErr := validateRecognitionLayoutManifestTargetsV2(targets, pageBounds); targetErr != nil {
		return RecognitionLayoutPlanV2{}, targetErr
	}
	observedByRef := make(map[string]SourcePixelRegion)
	geometryTargets := append([]RecognitionLayoutManifestTargetV2(nil), targets...)
	if input.InitialReadMode == RecognitionLayoutManifestWithContentV1 && input.ScopeInput != nil && input.ScopeInput.SourceReviewPolicy == RecognitionImageSourceUprightReviewPolicyV3 {
		for index, target := range targets {
			box := target.ObservedAnswerRegion
			if box == nil || validateRecognitionLayoutRegionV2(*box, pageBounds) != nil {
				continue
			}
			// 本题已观察到的作答属于同一来源，先保留其像素，再沿既有邻题规则派生上下文。
			observedByRef[target.ManifestRef] = *box
			r := target.Region
			combined := image.Rect(r.X, r.Y, r.X+r.Width, r.Y+r.Height).Union(image.Rect(box.X, box.Y, box.X+box.Width, box.Y+box.Height))
			geometryTargets[index].Region = SourcePixelRegion{X: combined.Min.X, Y: combined.Min.Y, Width: combined.Dx(), Height: combined.Dy()}
		}
	}
	for index := range targets {
		region := targets[index].Region
		if input.RecognitionFormat == RecognitionLayoutCompactV1 || input.RecognitionFormat == RecognitionLayoutCompactV2 || input.RecognitionFormat == RecognitionLayoutCompactV3 || input.RecognitionFormat == RecognitionLayoutCompactV4 {
			targets[index].Region = expandRecognitionLayoutRegionV2(geometryTargets, index, pageBounds)
			continue
		}
		// 紧框可能切掉首位数字；在冻结裁图前补充页内左侧上下文，最多半个题框高度。
		// 邻题之间只取空隙的一半，不能把邻题文字并入当前目标。
		leftPadding := min(region.Height/2, 32, region.X)
		rightmost := true
		for otherIndex := range targets {
			if otherIndex == index {
				continue
			}
			other := targets[otherIndex].Region
			verticalOverlap := region.Y < other.Y+other.Height &&
				other.Y < region.Y+region.Height
			if verticalOverlap && other.X < region.X {
				leftPadding = min(leftPadding, max(0, region.X-other.X-other.Width)/2)
			}
			if verticalOverlap && other.X > region.X {
				rightmost = false
			}
		}
		if rightmost {
			// 页边最右题目的手写答案可能越出模型紧框；只补一段页内右侧证据上下文。
			region.Width += min(region.Height, pageBounds.Dx()-region.X-region.Width)
		}
		region.X -= leftPadding
		region.Width += leftPadding
		targets[index].Region = region
	}
	// 同一视觉行的题框会有少量纵坐标噪声；先按中心纵坐标归入行带，再在行内从左到右排序。
	orderRegion := func(target RecognitionLayoutManifestTargetV2) SourcePixelRegion {
		region := target.Region
		if input.InitialReadMode == RecognitionLayoutManifestWithContentV1 && input.ScopeInput != nil && input.ScopeInput.SourceReviewPolicy == RecognitionImageSourceUprightReviewPolicyV3 {
			// 阅读顺序属于原题布局，不能随手写答案长度或裁图补边变化。
			region = originalByRef[target.ManifestRef]
			region.Width = min(region.Width, pageBounds.Dx()-region.X)
			region.Height = min(region.Height, pageBounds.Dy()-region.Y)
		}
		// 排序使用直立阅读视角，持久区域、裁图和批注仍保持原始像素坐标。
		switch input.PageOrientation.Rotation() {
		case 90:
			return SourcePixelRegion{X: pageBounds.Dy() - region.Y - region.Height, Y: region.X, Width: region.Height, Height: region.Width}
		case 180:
			return SourcePixelRegion{X: pageBounds.Dx() - region.X - region.Width, Y: pageBounds.Dy() - region.Y - region.Height, Width: region.Width, Height: region.Height}
		case 270:
			return SourcePixelRegion{X: region.Y, Y: pageBounds.Dx() - region.X - region.Width, Width: region.Height, Height: region.Width}
		}
		return region
	}
	sort.SliceStable(targets, func(left, right int) bool {
		leftRegion, rightRegion := orderRegion(targets[left]), orderRegion(targets[right])
		leftCenter := leftRegion.Y*2 + leftRegion.Height
		rightCenter := rightRegion.Y*2 + rightRegion.Height
		if leftCenter != rightCenter {
			return leftCenter < rightCenter
		}
		return leftRegion.X < rightRegion.X
	})
	for rowStart := 0; rowStart < len(targets); {
		anchor := orderRegion(targets[rowStart])
		anchorCenter := anchor.Y*2 + anchor.Height
		rowEnd := rowStart + 1
		for rowEnd < len(targets) {
			region := orderRegion(targets[rowEnd])
			delta := region.Y*2 + region.Height - anchorCenter
			if delta < 0 {
				delta = -delta
			}
			if delta > min(anchor.Height, region.Height) {
				break
			}
			rowEnd++
		}
		sort.SliceStable(targets[rowStart:rowEnd], func(left, right int) bool {
			leftTarget := targets[rowStart+left]
			rightTarget := targets[rowStart+right]
			leftRegion, rightRegion := orderRegion(leftTarget), orderRegion(rightTarget)
			if leftRegion.X != rightRegion.X {
				return leftRegion.X < rightRegion.X
			}
			return leftTarget.ManifestOrder < rightTarget.ManifestOrder
		})
		rowStart = rowEnd
	}
	if input.InitialReadMode == RecognitionLayoutManifestWithContentV1 && input.Scope != nil && input.PageOrientation != nil && input.PageOrientation.ClockwiseDegrees != 0 {
		// 横拍首读已按阅读顺序给出配对目标，不再用近似坐标反向重排小问。
		sort.SliceStable(targets, func(left, right int) bool { return targets[left].ManifestOrder < targets[right].ManifestOrder })
	}

	pageDigest := recognitionLayoutSHA256(input.PagePNG)
	if input.PageOrientation != nil && (!input.PageOrientation.Valid() || input.PageOrientation.PageDigest != pageDigest) {
		return RecognitionLayoutPlanV2{}, fmt.Errorf("%w: page orientation source differs", ErrRecognitionLayoutPlanInvalid)
	}
	plan := RecognitionLayoutPlanV2{
		PageOrientation:      input.PageOrientation,
		ScopeInput:           input.ScopeInput,
		Version:              RecognitionPlanVersionV2,
		InitialReadMode:      input.InitialReadMode,
		RecognitionFormat:    input.RecognitionFormat,
		SourceAdjudication:   input.EnableSourceAdjudication,
		PageDigest:           pageDigest,
		ManifestInvocationID: input.Manifest.InvocationID,
		ManifestResultDigest: input.Manifest.ResultDigest,
		Targets:              make([]RecognitionLayoutTargetV2, 0, len(targets)),
	}
	for index, target := range targets {
		if input.InitialReadMode == RecognitionLayoutManifestWithContentV1 && input.ScopeInput != nil &&
			(input.ScopeInput.SourceReviewPolicy == RecognitionImageSourceUprightReviewPolicyV2 || input.ScopeInput.SourceReviewPolicy == RecognitionImageSourceUprightReviewPolicyV3) &&
			len(input.Targets) == 1 && input.Scope != nil && input.Scope.Source == "inferred" &&
			len(input.Scope.SelectedOrders) == 1 && input.Scope.SelectedOrders[0] == 1 && len(input.Scope.Excluded) == 0 {
			// 单目标整页没有邻题，复核先保留已有宽视野，避免模型紧框切掉换行或页边公式。
			target.Region = recognitionLayoutAdjudicationRegion(target.Region, pageBounds)
		}
		if input.InitialReadMode == RecognitionLayoutManifestWithContentV1 && input.Scope != nil && input.PageOrientation != nil && input.PageOrientation.ClockwiseDegrees != 0 {
			// 复读同样需要完整横拍原页；不能等裁决阶段才补回已经截断的印刷题干。
			target.Region = SourcePixelRegion{Width: pageBounds.Dx(), Height: pageBounds.Dy()}
		}
		focus := target.Region
		var reviewFocus *SourcePixelRegion
		contextRegion := recognitionLayoutAdjudicationRegion(focus, pageBounds)
		if input.InitialReadMode == RecognitionLayoutManifestWithContentV1 && input.ScopeInput != nil && input.ScopeInput.IncludeSharedReviewRegions &&
			input.Scope != nil && len(input.Scope.Excluded) == 0 && len(input.Scope.SelectedOrders) == len(input.Targets) {
			policy := input.ScopeInput.SharedReviewPolicy
			includeInReview := policy == RecognitionSharedReviewWithBatch || policy == RecognitionSharedReviewSingleView || policy == RecognitionSharedReviewWholeGroup
			for _, dep := range input.Scope.Dependencies {
				if len(dep.ForOrders) < 2 || !slices.Contains(dep.ForOrders, target.ManifestOrder) {
					continue
				}
				// 同一张短图上所有目标共同引用一份材料时，紧框和材料框可能
				// 同时来自缩放预览。保留完整像素，仅用原框指认当前题。
				if policy == RecognitionSharedReviewWholeGroup && len(dep.ForOrders) == len(input.Targets) &&
					pageBounds.Dy()+2*recognitionLayoutContactPaddingV2 <= recognitionLayoutCompactHeightV1 {
					target.Region = SourcePixelRegion{Width: pageBounds.Dx(), Height: pageBounds.Dy()}
					contextRegion = target.Region
					break
				}
				if includeInReview {
					target.Region = unionRecognitionRegions(target.Region, dep.Region, pageBounds)
				}
				if includeInReview || policy == RecognitionSharedReviewByReference || strings.ContainsAny(dep.Text, "图①②③④⑤⑥⑦⑧⑨⑩") {
					contextRegion = unionRecognitionRegions(contextRegion, dep.Region, pageBounds)
				}
			}
			if focus != target.Region {
				reviewFocus = &focus
			}
		}
		crop, cropErr := recognitionLayoutCropPNG(page, target.Region)
		if cropErr != nil {
			return RecognitionLayoutPlanV2{}, cropErr
		}
		plan.Targets = append(plan.Targets, RecognitionLayoutTargetV2{
			TargetID: recognitionLayoutTargetIDV2(
				pageDigest,
				index+1,
				focus,
			),
			SourceNumberPath:   append([]string{}, target.SourceNumberPath...),
			DisplayLabel:       target.DisplayLabel,
			SourceSectionPath:  append([]string(nil), target.SourceSectionPath...),
			SourceSectionLabel: target.SourceSectionLabel,
			Region:             target.Region,
			CropDigest:         recognitionLayoutSHA256(crop),
			ReviewFocusRegion:  reviewFocus,
		})
		if input.Scope != nil {
			plan.Targets[len(plan.Targets)-1].ManifestOrder = target.ManifestOrder
		}
		if input.InitialReadMode == RecognitionLayoutManifestWithContentV1 {
			original := originalByRef[target.ManifestRef]
			plan.Targets[len(plan.Targets)-1].OriginalRegion = &original
		}
		if observed, ok := observedByRef[target.ManifestRef]; ok {
			plan.Targets[len(plan.Targets)-1].ObservedAnswerRegion = &observed
		}
		if input.EnableSourceAdjudication {
			original := originalByRef[target.ManifestRef]
			if input.InitialReadMode == RecognitionLayoutManifestWithContentV1 && input.Scope != nil && input.PageOrientation != nil && input.PageOrientation.ClockwiseDegrees != 0 {
				// 横拍页的近似紧框可能切断纵向题干与父材料；独立核验保留整页像素，仍按目标身份区分作答。
				// 低可信方向只触发补充上下文，不据此旋转原像素。
				contextRegion = SourcePixelRegion{Width: pageBounds.Dx(), Height: pageBounds.Dy()}
			}
			contextImage, contextErr := recognitionLayoutCropPNG(page, contextRegion)
			if contextErr != nil {
				return RecognitionLayoutPlanV2{}, contextErr
			}
			contextImage, contextErr = recognitionAdjudicationViewPNG(contextImage, plan.AdjudicationImageRotation())
			if contextErr != nil {
				return RecognitionLayoutPlanV2{}, contextErr
			}
			last := &plan.Targets[len(plan.Targets)-1]
			last.OriginalRegion, last.AdjudicationRegion = &original, &contextRegion
			last.AdjudicationDigest = recognitionLayoutSHA256(contextImage)
		}
	}

	if input.Scope != nil {
		// 完整候选先参与扩边与标识派生，之后才生成应答集合。
		plan.ScopeInput, plan.Scope = input.ScopeInput, input.Scope
		plan.ObservedTargets = append([]RecognitionLayoutTargetV2(nil), plan.Targets...)
		selected := map[int]bool{}
		for _, order := range input.Scope.SelectedOrders {
			selected[order] = true
		}
		plan.Targets = nil
		for _, target := range plan.ObservedTargets {
			if selected[target.ManifestOrder] {
				plan.Targets = append(plan.Targets, target)
			}
		}
		if err := validateRecognitionImageScopeV1(plan); err != nil {
			return RecognitionLayoutPlanV2{}, err
		}
		for _, dependency := range input.Scope.Dependencies {
			if err := validateRecognitionLayoutRegionV2(dependency.Region, pageBounds); err != nil {
				return RecognitionLayoutPlanV2{}, err
			}
		}
	} else if input.ScopeInput != nil {
		return RecognitionLayoutPlanV2{}, fmt.Errorf("image scope response is missing")
	}
	contactHeight := recognitionLayoutContactHeightV2
	if plan.RecognitionFormat == RecognitionLayoutCompactV1 || plan.RecognitionFormat == RecognitionLayoutCompactV2 || plan.RecognitionFormat == RecognitionLayoutCompactV3 || plan.RecognitionFormat == RecognitionLayoutCompactV4 {
		contactHeight = recognitionLayoutCompactHeightV1
	}
	for start, ordinal := 0, 1; plan.InitialReadMode == "" && start < len(plan.Targets); ordinal++ {
		end := start
		height := 2 * recognitionLayoutContactPaddingV2
		for end < len(plan.Targets) && end-start < RecognitionLayoutBatchTargetLimitV2 {
			nextHeight := height + plan.Targets[end].Region.Height
			if end > start {
				nextHeight += recognitionLayoutContactGapV2
			}
			if end > start && nextHeight > contactHeight {
				break
			}
			height = nextHeight
			end++
		}
		unit, unitErr := RecognitionLayoutBatchUnitV2(ordinal)
		if unitErr != nil {
			return RecognitionLayoutPlanV2{}, unitErr
		}
		targetIDs := make([]string, 0, end-start)
		for _, target := range plan.Targets[start:end] {
			targetIDs = append(targetIDs, target.TargetID)
		}
		batchImage, imageErr := recognitionLayoutContactSheetPNG(
			page,
			plan.Targets[start:end],
		)
		if imageErr != nil {
			return RecognitionLayoutPlanV2{}, imageErr
		}
		plan.Batches = append(plan.Batches, RecognitionLayoutBatchV2{
			Unit:        unit,
			TargetIDs:   targetIDs,
			InputDigest: recognitionLayoutSHA256(batchImage),
		})
		start = end
	}

	digest, err := recognitionLayoutAuthorizedPlanDigestV2(plan)
	if err != nil {
		return RecognitionLayoutPlanV2{}, err
	}
	plan.AuthorizedPlanDigest = digest
	return plan, nil
}

// BuildRecognitionLayoutBatchImageV2 根据源 PNG 和已授权计划重建临时 Provider 输入。
// 它校验每个持久化摘要，且绝不要求在计划中存储图像字节。
func BuildRecognitionLayoutBatchImageV2(
	pagePNG []byte,
	plan RecognitionLayoutPlanV2,
	unit RecognitionPhysicalUnit,
) ([]byte, error) {
	if plan.Version != RecognitionPlanVersionV2 ||
		recognitionLayoutSHA256(pagePNG) != plan.PageDigest {
		return nil, fmt.Errorf(
			"%w: source page does not match authorized plan",
			ErrRecognitionLayoutPlanInvalid,
		)
	}
	wantPlanDigest, err := recognitionLayoutAuthorizedPlanDigestV2(plan)
	if err != nil || wantPlanDigest != plan.AuthorizedPlanDigest {
		return nil, fmt.Errorf(
			"%w: authorized plan digest mismatch",
			ErrRecognitionLayoutPlanInvalid,
		)
	}

	var selected *RecognitionLayoutBatchV2
	for index := range plan.Batches {
		if plan.Batches[index].Unit == unit {
			selected = &plan.Batches[index]
			break
		}
	}
	if selected == nil {
		return nil, fmt.Errorf(
			"%w: batch unit %q is not authorized",
			ErrRecognitionLayoutPlanInvalid,
			unit,
		)
	}
	if len(selected.TargetIDs) < 1 || len(selected.TargetIDs) > RecognitionLayoutBatchTargetLimitV2 {
		return nil, fmt.Errorf(
			"%w: batch target count is invalid",
			ErrRecognitionLayoutPlanInvalid,
		)
	}

	targetByID := make(map[string]RecognitionLayoutTargetV2, len(plan.Targets))
	for _, target := range plan.Targets {
		if target.TargetID == "" {
			return nil, fmt.Errorf(
				"%w: empty target identity",
				ErrRecognitionLayoutPlanInvalid,
			)
		}
		if _, duplicate := targetByID[target.TargetID]; duplicate {
			return nil, fmt.Errorf(
				"%w: duplicate target identity",
				ErrRecognitionLayoutPlanInvalid,
			)
		}
		targetByID[target.TargetID] = target
	}
	batchTargets := make([]RecognitionLayoutTargetV2, 0, len(selected.TargetIDs))
	seen := make(map[string]struct{}, len(selected.TargetIDs))
	for _, targetID := range selected.TargetIDs {
		if _, duplicate := seen[targetID]; duplicate {
			return nil, fmt.Errorf(
				"%w: duplicate target in batch",
				ErrRecognitionLayoutPlanInvalid,
			)
		}
		seen[targetID] = struct{}{}
		target, exists := targetByID[targetID]
		if !exists {
			return nil, fmt.Errorf(
				"%w: batch target is not authorized",
				ErrRecognitionLayoutPlanInvalid,
			)
		}
		batchTargets = append(batchTargets, target)
	}

	page, err := png.Decode(bytes.NewReader(pagePNG))
	if err != nil {
		return nil, fmt.Errorf(
			"%w: source is not a decodable PNG: %v",
			ErrRecognitionLayoutPlanInvalid,
			err,
		)
	}
	for _, target := range batchTargets {
		if regionErr := validateRecognitionLayoutRegionV2(target.Region, page.Bounds()); regionErr != nil {
			return nil, regionErr
		}
		crop, cropErr := recognitionLayoutCropPNG(page, target.Region)
		if cropErr != nil || recognitionLayoutSHA256(crop) != target.CropDigest {
			return nil, fmt.Errorf(
				"%w: candidate crop digest mismatch",
				ErrRecognitionLayoutPlanInvalid,
			)
		}
	}
	result, err := recognitionLayoutContactSheetPNG(page, batchTargets)
	if err != nil {
		return nil, err
	}
	if recognitionLayoutSHA256(result) != selected.InputDigest {
		return nil, fmt.Errorf(
			"%w: batch input digest mismatch",
			ErrRecognitionLayoutPlanInvalid,
		)
	}
	return result, nil
}

// BuildRecognitionLayoutReviewBatchImageV1 从冻结目标顺序重建独立复读输入，不缩放原像素。
// 单成员保留原裁图；只有多成员拼图受紧凑高度限制。
func BuildRecognitionLayoutReviewBatchImageV1(pagePNG []byte, plan RecognitionLayoutPlanV2, targetIDs []string) ([]byte, error) {
	if err := ValidateRecognitionLayoutPlanV2(plan); err != nil {
		return nil, err
	}
	if plan.InitialReadMode != RecognitionLayoutManifestWithContentV1 || recognitionLayoutSHA256(pagePNG) != plan.PageDigest || len(targetIDs) < 1 || len(targetIDs) > RecognitionLayoutBatchTargetLimitV2 {
		return nil, fmt.Errorf("%w: invalid review image identity", ErrRecognitionLayoutPlanInvalid)
	}
	page, err := png.Decode(bytes.NewReader(pagePNG))
	if err != nil {
		return nil, err
	}
	targets := make([]RecognitionLayoutTargetV2, 0, len(targetIDs))
	previous := -1
	for _, id := range targetIDs {
		found := false
		for ordinal, target := range plan.Targets {
			if target.TargetID != id {
				continue
			}
			if ordinal <= previous {
				return nil, fmt.Errorf("%w: review target order drifted", ErrRecognitionLayoutPlanInvalid)
			}
			crop, cropErr := recognitionLayoutCropPNG(page, target.Region)
			if cropErr != nil || recognitionLayoutSHA256(crop) != target.CropDigest {
				return nil, fmt.Errorf("%w: review crop digest mismatch", ErrRecognitionLayoutPlanInvalid)
			}
			if len(targetIDs) == 1 {
				return crop, nil
			}
			targets = append(targets, target)
			previous, found = ordinal, true
			break
		}
		if !found {
			return nil, fmt.Errorf("%w: review target is not authorized", ErrRecognitionLayoutPlanInvalid)
		}
	}
	if layout := SharedRecognitionReviewLayout(plan, targets); layout != nil {
		if layout.Height > recognitionLayoutCompactHeightV1 {
			return nil, fmt.Errorf("%w: shared review image exceeds height limit", ErrRecognitionLayoutPlanInvalid)
		}
		return layout.render(page, targets)
	}
	result, err := recognitionLayoutContactSheetPNG(page, targets)
	if err != nil {
		return nil, err
	}
	config, err := png.DecodeConfig(bytes.NewReader(result))
	if err != nil || config.Height > recognitionLayoutCompactHeightV1 {
		return nil, fmt.Errorf("%w: review contact sheet exceeds height limit", ErrRecognitionLayoutPlanInvalid)
	}
	return result, nil
}

// BuildRecognitionLayoutRepairImageV2 重建获准用于单项修复的唯一 Provider 图像。
// 它将规范页面字节绑定到持久化计划，并在返回任何临时图像字节前重新校验本地派生的
// 裁剪摘要。
func BuildRecognitionLayoutRepairImageV2(
	pagePNG []byte,
	plan RecognitionLayoutPlanV2,
	candidateID string,
) ([]byte, error) {
	if recognitionLayoutSHA256(pagePNG) != plan.PageDigest ||
		ValidateRecognitionLayoutPlanV2(plan) != nil {
		return nil, fmt.Errorf(
			"%w: source page or authorized plan is invalid",
			ErrRecognitionLayoutPlanInvalid,
		)
	}
	var selected *RecognitionLayoutTargetV2
	for index := range plan.Targets {
		if plan.Targets[index].TargetID != candidateID {
			continue
		}
		if selected != nil {
			return nil, fmt.Errorf(
				"%w: repair candidate identity is duplicated",
				ErrRecognitionLayoutPlanInvalid,
			)
		}
		selected = &plan.Targets[index]
	}
	if selected == nil {
		return nil, fmt.Errorf(
			"%w: repair candidate is not authorized",
			ErrRecognitionLayoutPlanInvalid,
		)
	}
	page, err := png.Decode(bytes.NewReader(pagePNG))
	if err != nil || page.Bounds().Min.X != 0 || page.Bounds().Min.Y != 0 ||
		page.Bounds().Empty() {
		return nil, fmt.Errorf(
			"%w: source is not the canonical page PNG",
			ErrRecognitionLayoutPlanInvalid,
		)
	}
	if regionErr := validateRecognitionLayoutRegionV2(selected.Region, page.Bounds()); regionErr != nil {
		return nil, regionErr
	}
	crop, err := recognitionLayoutCropPNG(page, selected.Region)
	if err != nil || recognitionLayoutSHA256(crop) != selected.CropDigest {
		return nil, fmt.Errorf(
			"%w: repair candidate crop digest mismatch",
			ErrRecognitionLayoutPlanInvalid,
		)
	}
	return crop, nil
}

// BuildRecognitionLayoutAdjudicationImageV2 复原一次独立核验的完整上下文；不替换原裁片。
func BuildRecognitionLayoutAdjudicationImageV2(pagePNG []byte, plan RecognitionLayoutPlanV2, candidateID string) ([]byte, error) {
	if !plan.SourceAdjudication || recognitionLayoutSHA256(pagePNG) != plan.PageDigest || ValidateRecognitionLayoutPlanV2(plan) != nil {
		return nil, fmt.Errorf("%w: adjudication source or plan is invalid", ErrRecognitionLayoutPlanInvalid)
	}
	page, err := png.Decode(bytes.NewReader(pagePNG))
	if err != nil {
		return nil, fmt.Errorf("%w: adjudication page is invalid", ErrRecognitionLayoutPlanInvalid)
	}
	for _, target := range plan.Targets {
		if target.TargetID != candidateID {
			continue
		}
		if target.AdjudicationRegion == nil || validateRecognitionLayoutRegionV2(*target.AdjudicationRegion, page.Bounds()) != nil {
			return nil, fmt.Errorf("%w: adjudication region is invalid", ErrRecognitionLayoutPlanInvalid)
		}
		crop, cropErr := recognitionLayoutCropPNG(page, *target.AdjudicationRegion)
		if cropErr == nil {
			crop, cropErr = recognitionAdjudicationViewPNG(crop, plan.AdjudicationImageRotation())
		}
		if cropErr != nil || recognitionLayoutSHA256(crop) != target.AdjudicationDigest {
			return nil, fmt.Errorf("%w: adjudication image digest mismatch", ErrRecognitionLayoutPlanInvalid)
		}
		return crop, nil
	}
	return nil, fmt.Errorf("%w: adjudication target is not in plan", ErrRecognitionLayoutPlanInvalid)
}

// 核验保留完整边缘上下文，不以相邻题框截断伸出的手写；归属由原目标及印刷身份限定。
func unionRecognitionRegions(a, b SourcePixelRegion, page image.Rectangle) SourcePixelRegion {
	r := image.Rect(a.X, a.Y, a.X+a.Width, a.Y+a.Height).
		Union(image.Rect(b.X, b.Y, b.X+b.Width, b.Y+b.Height)).Intersect(page)
	return SourcePixelRegion{X: r.Min.X, Y: r.Min.Y, Width: r.Dx(), Height: r.Dy()}
}

func recognitionLayoutAdjudicationRegion(region SourcePixelRegion, bounds image.Rectangle) SourcePixelRegion {
	horizontal := min(160, max(96, region.Height))
	vertical := min(64, max(32, region.Height/4))
	left, top := max(0, region.X-horizontal), max(0, region.Y-vertical)
	right, bottom := min(bounds.Dx(), region.X+region.Width+horizontal), min(bounds.Dy(), region.Y+region.Height+vertical)
	return SourcePixelRegion{X: left, Y: top, Width: right - left, Height: bottom - top}
}

func RecognitionLayoutAdjudicationUnitV2(ordinal int) (RecognitionPhysicalUnit, error) {
	return recognitionLayoutPhysicalUnitV2("layout_adjudicate_", ordinal)
}

func RecognitionLayoutBatchUnitV2(ordinal int) (RecognitionPhysicalUnit, error) {
	return recognitionLayoutPhysicalUnitV2("layout_batch_", ordinal)
}

func RecognitionLayoutRepairUnitV2(ordinal int) (RecognitionPhysicalUnit, error) {
	return recognitionLayoutPhysicalUnitV2("layout_repair_", ordinal)
}

func recognitionLayoutPhysicalUnitV2(prefix string, ordinal int) (RecognitionPhysicalUnit, error) {
	if ordinal < 1 || ordinal > recognitionLayoutUnitOrdinalLimitV2 {
		return "", fmt.Errorf(
			"%w: physical unit ordinal must be 1..%d",
			ErrRecognitionLayoutPlanInvalid,
			recognitionLayoutUnitOrdinalLimitV2,
		)
	}
	unit := RecognitionPhysicalUnit(fmt.Sprintf("%s%04d", prefix, ordinal))
	if !unit.Valid() {
		return "", fmt.Errorf(
			"%w: non-canonical physical unit",
			ErrRecognitionLayoutPlanInvalid,
		)
	}
	return unit, nil
}

func validateRecognitionLayoutManifestSuccessV2(success RecognitionLayoutManifestSuccessV2) error {
	if success.InvocationID == "" || strings.TrimSpace(success.InvocationID) != success.InvocationID {
		return fmt.Errorf(
			"%w: manifest invocation identity is empty or non-canonical",
			ErrRecognitionLayoutPlanInvalid,
		)
	}
	if !validRecognitionLayoutSHA256(success.ResultDigest) {
		return fmt.Errorf(
			"%w: manifest result digest is non-canonical",
			ErrRecognitionLayoutPlanInvalid,
		)
	}
	return nil
}

func validateRecognitionLayoutManifestTargetsV2(
	targets []RecognitionLayoutManifestTargetV2,
	pageBounds image.Rectangle,
) error {
	refs := make(map[string]struct{}, len(targets))
	orders := make(map[int]struct{}, len(targets))
	for _, target := range targets {
		refOrder, ok := recognitionLayoutManifestRefOrderV2(target.ManifestRef)
		if !ok || refOrder > len(targets) {
			return fmt.Errorf(
				"%w: manifest reference is outside the canonical exact-set",
				ErrRecognitionLayoutPlanInvalid,
			)
		}
		if target.ManifestOrder < 1 || target.ManifestOrder > len(targets) {
			return fmt.Errorf(
				"%w: manifest order is outside the exact-set",
				ErrRecognitionLayoutPlanInvalid,
			)
		}
		if refOrder != target.ManifestOrder {
			return fmt.Errorf(
				"%w: manifest reference and order disagree",
				ErrRecognitionLayoutPlanInvalid,
			)
		}
		if _, duplicate := refs[target.ManifestRef]; duplicate {
			return fmt.Errorf(
				"%w: duplicate manifest reference",
				ErrRecognitionLayoutPlanInvalid,
			)
		}
		if _, duplicate := orders[target.ManifestOrder]; duplicate {
			return fmt.Errorf(
				"%w: duplicate manifest order",
				ErrRecognitionLayoutPlanInvalid,
			)
		}
		refs[target.ManifestRef] = struct{}{}
		orders[target.ManifestOrder] = struct{}{}
		if err := validateRecognitionLayoutSourceNumberV2(
			target.SourceNumberPath,
			target.DisplayLabel,
		); err != nil {
			return err
		}
		if err := validateRecognitionLayoutSourceSectionV2(
			target.SourceSectionPath,
			target.SourceSectionLabel,
		); err != nil {
			return err
		}
		if err := validateRecognitionLayoutRegionV2(target.Region, pageBounds); err != nil {
			return err
		}
	}
	return nil
}

func recognitionLayoutManifestRefOrderV2(ref string) (int, bool) {
	const prefix = "manifest_"
	if len(ref) != len(prefix)+4 || !strings.HasPrefix(ref, prefix) {
		return 0, false
	}
	ordinal, err := strconv.Atoi(ref[len(prefix):])
	return ordinal, err == nil && ordinal > 0
}

func validateRecognitionLayoutRegionV2(region SourcePixelRegion, bounds image.Rectangle) error {
	if region.X < 0 || region.Y < 0 || region.Width <= 0 || region.Height <= 0 ||
		region.X > bounds.Dx() || region.Y > bounds.Dy() ||
		region.Width > bounds.Dx()-region.X ||
		region.Height > bounds.Dy()-region.Y {
		return fmt.Errorf(
			"%w: target source-pixel region is outside the page",
			ErrRecognitionLayoutPlanInvalid,
		)
	}
	return nil
}

func validateRecognitionLayoutSourceNumberV2(path []string, label string) error {
	labelPresent := label != ""
	if labelPresent && strings.TrimSpace(label) != label {
		return fmt.Errorf(
			"%w: source display label is non-canonical",
			ErrRecognitionLayoutPlanInvalid,
		)
	}
	if (len(path) > 0) != labelPresent {
		return fmt.Errorf(
			"%w: source number path and display label must be paired",
			ErrRecognitionLayoutPlanInvalid,
		)
	}
	for _, token := range path {
		if token == "" || strings.TrimSpace(token) != token {
			return fmt.Errorf(
				"%w: source number path contains an empty or non-canonical token",
				ErrRecognitionLayoutPlanInvalid,
			)
		}
	}
	return nil
}

func validateRecognitionLayoutSourceSectionV2(path []string, label string) error {
	labelPresent := label != ""
	if labelPresent && strings.TrimSpace(label) != label {
		return fmt.Errorf(
			"%w: source section label is non-canonical",
			ErrRecognitionLayoutPlanInvalid,
		)
	}
	if len(path) > 0 && !labelPresent {
		return fmt.Errorf(
			"%w: source section path requires a label",
			ErrRecognitionLayoutPlanInvalid,
		)
	}
	for _, token := range path {
		if token == "" || strings.TrimSpace(token) != token {
			return fmt.Errorf(
				"%w: source section path contains an empty or non-canonical token",
				ErrRecognitionLayoutPlanInvalid,
			)
		}
	}
	return nil
}

func recognitionLayoutTargetIDV2(
	pageDigest string,
	ordinal int,
	region SourcePixelRegion,
) string {
	identity := struct {
		Contract   string            `json:"contract"`
		PageDigest string            `json:"page_digest"`
		Ordinal    int               `json:"ordinal"`
		Region     SourcePixelRegion `json:"region"`
	}{
		Contract:   "recognition_layout_target_v2",
		PageDigest: pageDigest,
		Ordinal:    ordinal,
		Region:     region,
	}
	encoded, _ := json.Marshal(identity)
	digest := sha256.Sum256(encoded)
	return "layout_target_v2_" + hex.EncodeToString(digest[:])
}

// expandRecognitionLayoutRegionV2 在原图及相邻题边界内补充四侧上下文，保留分数上下沿。
// 使用未扩张的同一组框计算，结果不依赖遍历先后，不改变已授权的历史裁片。
func expandRecognitionLayoutRegionV2(targets []RecognitionLayoutManifestTargetV2, index int, bounds image.Rectangle) SourcePixelRegion {
	r := targets[index].Region
	padding := min(32, max(8, r.Height/2))
	horizontalPadding := min(64, max(16, r.Height))
	left, right := min(horizontalPadding, r.X), min(horizontalPadding, bounds.Dx()-r.X-r.Width)
	top, bottom := min(padding, r.Y), min(padding, bounds.Dy()-r.Y-r.Height)
	for i, target := range targets {
		if i == index {
			continue
		}
		n := target.Region
		if r.Y < n.Y+n.Height && n.Y < r.Y+r.Height {
			// 同列题框的轻微横向偏移不代表左右邻题，按两框实际边缘限定上下文。
			if n.X+n.Width <= r.X {
				left = min(left, max(0, r.X-n.X-n.Width))
			}
			if n.X >= r.X+r.Width {
				right = min(right, max(0, n.X-r.X-r.Width))
			}
		}
		if r.X < n.X+n.Width && n.X < r.X+r.Width {
			if n.Y < r.Y {
				top = min(top, max(0, r.Y-n.Y-n.Height)/2)
			}
			if n.Y > r.Y {
				bottom = min(bottom, max(0, n.Y-r.Y-r.Height)/2)
			}
		}
	}
	return SourcePixelRegion{X: r.X - left, Y: r.Y - top, Width: r.Width + left + right, Height: r.Height + top + bottom}
}

func recognitionLayoutCropPNG(source image.Image, region SourcePixelRegion) ([]byte, error) {
	crop := image.NewRGBA(image.Rect(0, 0, region.Width, region.Height))
	draw.Draw(
		crop,
		crop.Bounds(),
		source,
		image.Pt(region.X, region.Y),
		draw.Src,
	)
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, crop); err != nil {
		return nil, fmt.Errorf(
			"%w: encode candidate crop: %v",
			ErrRecognitionLayoutPlanInvalid,
			err,
		)
	}
	return encoded.Bytes(), nil
}

func recognitionLayoutContactSheetPNG(
	source image.Image,
	targets []RecognitionLayoutTargetV2,
) ([]byte, error) {
	if len(targets) < 1 || len(targets) > RecognitionLayoutBatchTargetLimitV2 {
		return nil, fmt.Errorf(
			"%w: contact sheet target count must be 1..%d",
			ErrRecognitionLayoutPlanInvalid,
			RecognitionLayoutBatchTargetLimitV2,
		)
	}
	maxWidth, contentHeight := 0, 0
	for _, target := range targets {
		if target.Region.Width > maxWidth {
			maxWidth = target.Region.Width
		}
		contentHeight += target.Region.Height
	}
	width := maxWidth + 2*recognitionLayoutContactPaddingV2
	height := contentHeight + 2*recognitionLayoutContactPaddingV2 + recognitionLayoutContactGapV2*(len(targets)-1)
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf(
			"%w: contact sheet dimensions overflowed",
			ErrRecognitionLayoutPlanInvalid,
		)
	}
	sheet := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(sheet, sheet.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	top := recognitionLayoutContactPaddingV2
	for _, target := range targets {
		destination := image.Rect(
			recognitionLayoutContactPaddingV2,
			top,
			recognitionLayoutContactPaddingV2+target.Region.Width,
			top+target.Region.Height,
		)
		draw.Draw(
			sheet,
			destination,
			source,
			image.Pt(target.Region.X, target.Region.Y),
			draw.Src,
		)
		top += target.Region.Height + recognitionLayoutContactGapV2
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, sheet); err != nil {
		return nil, fmt.Errorf(
			"%w: encode batch contact sheet: %v",
			ErrRecognitionLayoutPlanInvalid,
			err,
		)
	}
	return encoded.Bytes(), nil
}

// RebindRecognitionLayoutManifestV2 复用已验证计划，仅绑定新清单回执身份。
func RebindRecognitionLayoutManifestV2(plan RecognitionLayoutPlanV2, manifestID string) (RecognitionLayoutPlanV2, error) {
	if err := ValidateRecognitionLayoutPlanV2(plan); err != nil {
		return RecognitionLayoutPlanV2{}, err
	}
	plan.ManifestInvocationID = manifestID
	var err error
	plan.AuthorizedPlanDigest, err = recognitionLayoutAuthorizedPlanDigestV2(plan)
	if err != nil {
		return RecognitionLayoutPlanV2{}, err
	}
	return plan, ValidateRecognitionLayoutPlanV2(plan)
}

func recognitionLayoutAuthorizedPlanDigestV2(plan RecognitionLayoutPlanV2) (string, error) {
	canonical := struct {
		PageOrientation      *RecognitionPageOrientationV1 `json:"page_orientation,omitempty"`
		ScopeInput           *RecognitionImageScopeInputV1 `json:"scope_input,omitempty"`
		Scope                *RecognitionImageScopeV1      `json:"scope,omitempty"`
		ObservedTargets      []RecognitionLayoutTargetV2   `json:"observed_targets,omitempty"`
		InitialReadMode      string                        `json:"initial_read_mode,omitempty"`
		Contract             string                        `json:"contract"`
		Version              int                           `json:"version"`
		RecognitionFormat    string                        `json:"recognition_format,omitempty"`
		PageDigest           string                        `json:"page_digest"`
		ManifestInvocationID string                        `json:"manifest_invocation_id"`
		ManifestResultDigest string                        `json:"manifest_result_digest"`
		Targets              []RecognitionLayoutTargetV2   `json:"targets"`
		Batches              []RecognitionLayoutBatchV2    `json:"batches"`
	}{
		ScopeInput: plan.ScopeInput, Scope: plan.Scope, ObservedTargets: plan.ObservedTargets,
		PageOrientation:      plan.PageOrientation,
		InitialReadMode:      plan.InitialReadMode,
		Contract:             "recognition_layout_authorized_plan_v2",
		Version:              plan.Version,
		RecognitionFormat:    plan.RecognitionFormat,
		PageDigest:           plan.PageDigest,
		ManifestInvocationID: plan.ManifestInvocationID,
		ManifestResultDigest: plan.ManifestResultDigest,
		Targets:              plan.Targets,
		Batches:              plan.Batches,
	}
	encoded, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf(
			"%w: encode authorized plan: %v",
			ErrRecognitionLayoutPlanInvalid,
			err,
		)
	}
	return recognitionLayoutSHA256(encoded), nil
}

func recognitionLayoutSHA256(value []byte) string {
	digest := sha256.Sum256(value)
	return "sha256:" + hex.EncodeToString(digest[:])
}

func validRecognitionLayoutSHA256(value string) bool {
	if len(value) != len("sha256:")+sha256.Size*2 ||
		!strings.HasPrefix(value, "sha256:") {
		return false
	}
	hexadecimal := strings.TrimPrefix(value, "sha256:")
	if strings.ToLower(hexadecimal) != hexadecimal {
		return false
	}
	_, err := hex.DecodeString(hexadecimal)
	return err == nil
}
