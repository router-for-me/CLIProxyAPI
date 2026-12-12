package gemini

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

type antigravityToolPartRef struct {
	contentIdx int
	partIdx    int
	fieldKey   string
	name       string
	id         string
	hasID      bool
}

type antigravityToolExchange struct {
	calls     []antigravityToolPartRef
	responses []antigravityToolPartRef
}

type antigravityToolPartCoord struct {
	contentIdx int
	partIdx    int
}

type antigravityToolPartUpdate struct {
	fieldKey string
	id       string
}

// EnsureAntigravityClaudeFunctionCallIDsDoc fills missing functionCall and
// functionResponse IDs in place on doc for Antigravity Claude/Anthropic targets.
// Existing non-empty string IDs are preserved verbatim; returns true when doc
// was modified.
func EnsureAntigravityClaudeFunctionCallIDsDoc(modelName string, doc *ojson.Doc) bool {
	return ensureAntigravityClaudeFunctionCallIDsDocAt(modelName, doc, "request.")
}

func ensureAntigravityClaudeFunctionCallIDsDocAt(modelName string, doc *ojson.Doc, prefix string) bool {
	if doc == nil || !util.IsClaudeModel(modelName) {
		return false
	}
	contentsPath := prefix + "contents"
	contents := doc.Get(contentsPath)
	if !contents.IsArray() {
		return false
	}

	if !antigravityContentsHaveMissingToolIDs(contents) {
		return false
	}

	exchanges, usedIDs, usedCallIDs := collectAntigravityToolExchanges(contents)
	if len(exchanges) == 0 {
		return false
	}

	nextSeq := 0
	nextSyntheticID := func() string {
		for {
			nextSeq++
			candidate := fmt.Sprintf("call_%d", nextSeq)
			if _, exists := usedIDs[candidate]; !exists {
				usedIDs[candidate] = struct{}{}
				return candidate
			}
		}
	}

	updates := make(map[antigravityToolPartCoord]antigravityToolPartUpdate)
	changedContents := make(map[int]struct{})
	recordUpdate := func(ref antigravityToolPartRef, id string) {
		if ref.hasID || id == "" {
			return
		}
		updates[antigravityToolPartCoord{contentIdx: ref.contentIdx, partIdx: ref.partIdx}] = antigravityToolPartUpdate{
			fieldKey: ref.fieldKey,
			id:       id,
		}
		changedContents[ref.contentIdx] = struct{}{}
	}

	for i := range exchanges {
		resolveAntigravityToolExchange(&exchanges[i], usedCallIDs, nextSyntheticID, recordUpdate)
	}
	if len(updates) == 0 {
		return false
	}

	contentItems := translatorcommon.NewRawArrayItems(contents.Get("#").Int())
	writeFailed := false
	contentIdx := 0
	contents.ForEach(func(_, content ojson.Result) bool {
		if _, modified := changedContents[contentIdx]; !modified {
			contentItems = append(contentItems, []byte(content.Raw))
			contentIdx++
			return true
		}
		parts := content.Get("parts")
		if !content.IsObject() || !parts.IsArray() {
			contentItems = append(contentItems, []byte(content.Raw))
			contentIdx++
			return true
		}

		partItems := make([][]byte, 0, 4)
		partIdx := 0
		parts.ForEach(func(_, part ojson.Result) bool {
			upd, ok := updates[antigravityToolPartCoord{contentIdx: contentIdx, partIdx: partIdx}]
			if !ok {
				partItems = append(partItems, []byte(part.Raw))
				partIdx++
				return true
			}
			partDoc := ojson.NewDocString(part.Raw)
			if errSet := partDoc.Set(upd.fieldKey+".id", upd.id); errSet != nil {
				writeFailed = true
				return false
			}
			partItems = append(partItems, partDoc.Bytes())
			partIdx++
			return true
		})
		if writeFailed {
			return false
		}

		contentDoc := ojson.NewDocString(content.Raw)
		if errSetParts := contentDoc.SetRawBytes("parts", translatorcommon.JoinRawArray(partItems)); errSetParts != nil {
			writeFailed = true
			return false
		}
		contentItems = append(contentItems, contentDoc.Bytes())
		contentIdx++
		return true
	})
	if writeFailed {
		return false
	}

	if errSetContents := doc.SetRawBytes(contentsPath, translatorcommon.JoinRawArray(contentItems)); errSetContents != nil {
		return false
	}
	return true
}

func antigravityToolTurnRoles(content ojson.Result) (allowCall, allowResp bool) {
	role := strings.ToLower(strings.TrimSpace(content.Get("role").String()))
	allowCall = role == "model" || role == "assistant" || role == ""
	allowResp = role == "user" || role == "function" || role == ""
	return allowCall, allowResp
}

func antigravityToolPartObj(part ojson.Result, allowCall, allowResp bool) (isCall bool, fieldKey string, obj ojson.Result, ok bool) {
	if !part.IsObject() {
		return false, "", ojson.Result{}, false
	}
	if allowCall {
		if fc := part.Get("functionCall"); fc.IsObject() {
			return true, "functionCall", fc, true
		}
		if fc := part.Get("function_call"); fc.IsObject() {
			return true, "function_call", fc, true
		}
	}
	if allowResp {
		if fr := part.Get("functionResponse"); fr.IsObject() {
			return false, "functionResponse", fr, true
		}
		if fr := part.Get("function_response"); fr.IsObject() {
			return false, "function_response", fr, true
		}
	}
	return false, "", ojson.Result{}, false
}

func antigravityToolID(obj ojson.Result) (string, bool) {
	idRes := obj.Get("id")
	if idRes.Type != ojson.String || idRes.Str == "" {
		return "", false
	}
	return idRes.Str, true
}

func antigravityContentsHaveMissingToolIDs(contents ojson.Result) bool {
	hasMissing := false
	contents.ForEach(func(_, content ojson.Result) bool {
		if !content.IsObject() {
			return true
		}
		parts := content.Get("parts")
		if !parts.IsArray() {
			return true
		}
		allowCall, allowResp := antigravityToolTurnRoles(content)
		if !allowCall && !allowResp {
			return true
		}
		parts.ForEach(func(_, part ojson.Result) bool {
			_, _, obj, ok := antigravityToolPartObj(part, allowCall, allowResp)
			if !ok {
				return true
			}
			if _, hasID := antigravityToolID(obj); !hasID {
				hasMissing = true
				return false
			}
			return true
		})
		return !hasMissing
	})
	return hasMissing
}

func collectAntigravityToolExchanges(contents ojson.Result) ([]antigravityToolExchange, map[string]struct{}, map[string]struct{}) {
	var exchanges []antigravityToolExchange
	usedIDs := make(map[string]struct{})
	usedCallIDs := make(map[string]struct{})

	var current *antigravityToolExchange
	flushCurrent := func() {
		if current != nil {
			exchanges = append(exchanges, *current)
			current = nil
		}
	}

	contentIdx := 0
	contents.ForEach(func(_, content ojson.Result) bool {
		defer func() { contentIdx++ }()
		if !content.IsObject() {
			flushCurrent()
			return true
		}
		parts := content.Get("parts")
		if !parts.IsArray() {
			flushCurrent()
			return true
		}

		allowCall, allowResp := antigravityToolTurnRoles(content)
		var turnCalls []antigravityToolPartRef
		var turnResps []antigravityToolPartRef

		partIdx := 0
		parts.ForEach(func(_, part ojson.Result) bool {
			defer func() { partIdx++ }()
			isCall, fieldKey, obj, ok := antigravityToolPartObj(part, allowCall, allowResp)
			if !ok {
				return true
			}
			id, hasID := antigravityToolID(obj)
			if hasID {
				usedIDs[id] = struct{}{}
				if isCall {
					usedCallIDs[id] = struct{}{}
				}
			}
			ref := antigravityToolPartRef{
				contentIdx: contentIdx,
				partIdx:    partIdx,
				fieldKey:   fieldKey,
				name:       strings.TrimSpace(obj.Get("name").String()),
				id:         id,
				hasID:      hasID,
			}
			if isCall {
				turnCalls = append(turnCalls, ref)
			} else {
				turnResps = append(turnResps, ref)
			}
			return true
		})

		switch {
		case len(turnCalls) > 0 && len(turnResps) == 0:
			if current != nil && len(current.responses) == 0 {
				current.calls = append(current.calls, turnCalls...)
			} else {
				flushCurrent()
				current = &antigravityToolExchange{calls: turnCalls}
			}
		case len(turnResps) > 0 && len(turnCalls) == 0:
			if current != nil {
				current.responses = append(current.responses, turnResps...)
			} else {
				exchanges = append(exchanges, antigravityToolExchange{responses: turnResps})
			}
		case len(turnCalls) > 0 && len(turnResps) > 0:
			flushCurrent()
			exchanges = append(exchanges, antigravityToolExchange{calls: turnCalls, responses: turnResps})
		default:
			flushCurrent()
		}
		return true
	})
	flushCurrent()
	return exchanges, usedIDs, usedCallIDs
}

// antigravityMatchCost orders candidate matchings lexicographically by:
//  1. maximizing exact non-empty tool-name matches,
//  2. maximizing total paired calls/responses,
//  3. maximizing matched existing explicit IDs,
//  4. preferring earlier call/response positions on partial matches, and
//  5. preserving monotone FIFO order via the rearrangement inequality (-cIdx*rIdx).
type antigravityMatchCost struct {
	negExactName  int
	negPairs      int
	negExplicitID int
	indexSum      int64
	negIndexProd  int64
}

func (a antigravityMatchCost) add(b antigravityMatchCost) antigravityMatchCost {
	return antigravityMatchCost{
		negExactName:  a.negExactName + b.negExactName,
		negPairs:      a.negPairs + b.negPairs,
		negExplicitID: a.negExplicitID + b.negExplicitID,
		indexSum:      a.indexSum + b.indexSum,
		negIndexProd:  a.negIndexProd + b.negIndexProd,
	}
}

func (a antigravityMatchCost) neg() antigravityMatchCost {
	return antigravityMatchCost{
		negExactName:  -a.negExactName,
		negPairs:      -a.negPairs,
		negExplicitID: -a.negExplicitID,
		indexSum:      -a.indexSum,
		negIndexProd:  -a.negIndexProd,
	}
}

func (a antigravityMatchCost) less(b antigravityMatchCost) bool {
	if a.negExactName != b.negExactName {
		return a.negExactName < b.negExactName
	}
	if a.negPairs != b.negPairs {
		return a.negPairs < b.negPairs
	}
	if a.negExplicitID != b.negExplicitID {
		return a.negExplicitID < b.negExplicitID
	}
	if a.indexSum != b.indexSum {
		return a.indexSum < b.indexSum
	}
	return a.negIndexProd < b.negIndexProd
}

func antigravityPairCost(ex *antigravityToolExchange, cIdx, rIdx int) antigravityMatchCost {
	call := ex.calls[cIdx]
	resp := ex.responses[rIdx]
	sameName := 0
	if resp.name != "" && call.name == resp.name {
		sameName = 1
	}
	explicitID := 0
	if call.hasID || resp.hasID {
		explicitID = 1
	}
	return antigravityMatchCost{
		negExactName:  -sameName,
		negPairs:      -1,
		negExplicitID: -explicitID,
		indexSum:      int64(cIdx + rIdx),
		negIndexProd:  -int64(cIdx) * int64(rIdx),
	}
}

func resolveAntigravityToolExchange(
	ex *antigravityToolExchange,
	usedCallIDs map[string]struct{},
	nextSyntheticID func() string,
	recordUpdate func(antigravityToolPartRef, string),
) {
	callMatched := make([]bool, len(ex.calls))
	respMatched := make([]bool, len(ex.responses))

	pair := func(cIdx, rIdx int) {
		call := ex.calls[cIdx]
		resp := ex.responses[rIdx]
		callMatched[cIdx] = true
		respMatched[rIdx] = true
		switch {
		case call.hasID && !resp.hasID:
			recordUpdate(resp, call.id)
		case !call.hasID && resp.hasID:
			usedCallIDs[resp.id] = struct{}{}
			recordUpdate(call, resp.id)
		case !call.hasID && !resp.hasID:
			newID := nextSyntheticID()
			usedCallIDs[newID] = struct{}{}
			recordUpdate(call, newID)
			recordUpdate(resp, newID)
		}
	}

	// Step 1: Lock explicit exact-ID pairs so other responses never steal a
	// call already claimed by an explicit response ID.
	for rIdx, resp := range ex.responses {
		if !resp.hasID {
			continue
		}
		for cIdx, call := range ex.calls {
			if callMatched[cIdx] || !call.hasID {
				continue
			}
			if call.id == resp.id {
				callMatched[cIdx] = true
				respMatched[rIdx] = true
				break
			}
		}
	}

	// Step 2: Match remaining unmatched responses and calls globally under
	// antigravityMatchCost. First lock provably-optimal O(N) exact-name groups:
	//   - equal-count all-ID-less same-name groups (uniquely optimal in FIFO order), and
	//   - unique-name single pairs (with single-sided unique ID if any).
	// Any remaining ambiguous subset is solved with exact O(N)-memory implicit-graph
	// minimum-cost flow.
	matchedCallForResp := make([]int, len(ex.responses))
	for i := range matchedCallForResp {
		matchedCallForResp[i] = -1
	}

	callsByName := make(map[string][]int)
	callNameHasExplicit := make(map[string]bool)
	for cIdx, call := range ex.calls {
		if callMatched[cIdx] || call.name == "" {
			continue
		}
		callsByName[call.name] = append(callsByName[call.name], cIdx)
		if call.hasID {
			callNameHasExplicit[call.name] = true
		}
	}

	respsByName := make(map[string][]int)
	respNameHasExplicit := make(map[string]bool)
	respIDCount := make(map[string]int)
	for rIdx, resp := range ex.responses {
		if respMatched[rIdx] {
			continue
		}
		if resp.hasID {
			if _, taken := usedCallIDs[resp.id]; taken {
				continue
			}
			respIDCount[resp.id]++
		}
		if resp.name != "" {
			respsByName[resp.name] = append(respsByName[resp.name], rIdx)
			if resp.hasID {
				respNameHasExplicit[resp.name] = true
			}
		}
	}

	preLockedCall := make([]bool, len(ex.calls))
	preLockedResp := make([]bool, len(ex.responses))
	for name, rList := range respsByName {
		cList := callsByName[name]
		if len(cList) == 0 || len(cList) != len(rList) {
			continue
		}
		if !callNameHasExplicit[name] && !respNameHasExplicit[name] {
			for i := range cList {
				preLockedCall[cList[i]] = true
				preLockedResp[rList[i]] = true
				matchedCallForResp[rList[i]] = cList[i]
			}
			continue
		}
		if len(cList) == 1 {
			cIdx := cList[0]
			rIdx := rList[0]
			call := ex.calls[cIdx]
			resp := ex.responses[rIdx]
			if call.hasID && resp.hasID {
				continue
			}
			if resp.hasID && respIDCount[resp.id] != 1 {
				continue
			}
			preLockedCall[cIdx] = true
			preLockedResp[rIdx] = true
			matchedCallForResp[rIdx] = cIdx
		}
	}

	unmatchedCalls := make([]int, 0, len(ex.calls))
	for cIdx := range ex.calls {
		if !callMatched[cIdx] && !preLockedCall[cIdx] {
			unmatchedCalls = append(unmatchedCalls, cIdx)
		}
	}
	unmatchedResps := make([]int, 0, len(ex.responses))
	for rIdx, resp := range ex.responses {
		if respMatched[rIdx] || preLockedResp[rIdx] {
			continue
		}
		if resp.hasID {
			if _, taken := usedCallIDs[resp.id]; taken {
				continue
			}
		}
		unmatchedResps = append(unmatchedResps, rIdx)
	}

	if len(unmatchedCalls) > 0 && len(unmatchedResps) > 0 {
		matchAntigravityExchangeOptimal(ex, unmatchedCalls, unmatchedResps, func(cIdx, rIdx int) {
			matchedCallForResp[rIdx] = cIdx
		})
	}

	for rIdx, cIdx := range matchedCallForResp {
		if cIdx >= 0 {
			pair(cIdx, rIdx)
		}
	}

	// Step 3: Synthesize unique IDs for any remaining unpaired ID-less calls
	// and responses.
	for cIdx, call := range ex.calls {
		if callMatched[cIdx] || call.hasID {
			continue
		}
		newID := nextSyntheticID()
		usedCallIDs[newID] = struct{}{}
		recordUpdate(call, newID)
	}
	for rIdx, resp := range ex.responses {
		if respMatched[rIdx] || resp.hasID {
			continue
		}
		recordUpdate(resp, nextSyntheticID())
	}
}

// matchAntigravityExchangeOptimal solves exact minimum-cost bipartite matching
// on an implicit residual graph using O(numCalls + numResps) memory (no N^2
// edge table allocation). Duplicate explicit response IDs share a capacity-1
// group node so at most one response per distinct ID can pair with a call.
func matchAntigravityExchangeOptimal(
	ex *antigravityToolExchange,
	unmatchedCalls []int,
	unmatchedResps []int,
	pair func(cIdx, rIdx int),
) {
	numResps := len(unmatchedResps)
	numCalls := len(unmatchedCalls)

	respGroup := make([]int, numResps)
	for i := range respGroup {
		respGroup[i] = -1
	}
	var respIDToGroup map[string]int
	var groupResps [][]int
	for i, rIdx := range unmatchedResps {
		resp := ex.responses[rIdx]
		if !resp.hasID {
			continue
		}
		if respIDToGroup == nil {
			respIDToGroup = make(map[string]int)
		}
		g, exists := respIDToGroup[resp.id]
		if !exists {
			g = len(groupResps)
			respIDToGroup[resp.id] = g
			groupResps = append(groupResps, nil)
		}
		respGroup[i] = g
		groupResps[g] = append(groupResps[g], i)
	}

	numGroups := len(groupResps)
	source := 0
	respBase := 1
	callBase := respBase + numResps
	sink := callBase + numCalls
	groupBase := sink + 1
	numNodes := groupBase + numGroups

	matchResp := make([]int, numResps)
	for i := range matchResp {
		matchResp[i] = -1
	}
	matchCall := make([]int, numCalls)
	for j := range matchCall {
		matchCall[j] = -1
	}
	groupMatchedResp := make([]int, numGroups)
	for g := range groupMatchedResp {
		groupMatchedResp[g] = -1
	}

	var zeroCost antigravityMatchCost
	dist := make([]antigravityMatchCost, numNodes)
	reached := make([]bool, numNodes)
	inQueue := make([]bool, numNodes)
	prevNode := make([]int, numNodes)
	queue := make([]int, numNodes)

	for {
		clear(reached)
		clear(inQueue)
		qHead, qTail, qLen := 0, 0, 0
		enqueue := func(node int) {
			if inQueue[node] {
				return
			}
			inQueue[node] = true
			queue[qTail] = node
			qTail++
			if qTail == numNodes {
				qTail = 0
			}
			qLen++
		}
		relax := func(u, v int, edgeCost antigravityMatchCost) {
			cand := dist[u].add(edgeCost)
			if !reached[v] || cand.less(dist[v]) {
				reached[v] = true
				dist[v] = cand
				prevNode[v] = u
				enqueue(v)
			}
		}

		reached[source] = true
		dist[source] = zeroCost
		enqueue(source)

		for qLen > 0 {
			u := queue[qHead]
			qHead++
			if qHead == numNodes {
				qHead = 0
			}
			qLen--
			inQueue[u] = false

			switch {
			case u == source:
				for i := 0; i < numResps; i++ {
					if respGroup[i] < 0 && matchResp[i] < 0 {
						relax(u, respBase+i, zeroCost)
					}
				}
				for g := 0; g < numGroups; g++ {
					if groupMatchedResp[g] < 0 {
						relax(u, groupBase+g, zeroCost)
					}
				}
			case u >= groupBase:
				g := u - groupBase
				for _, i := range groupResps[g] {
					if groupMatchedResp[g] != i {
						relax(u, respBase+i, zeroCost)
					}
				}
			case u >= respBase && u < callBase:
				i := u - respBase
				if g := respGroup[i]; g >= 0 && groupMatchedResp[g] == i {
					relax(u, groupBase+g, zeroCost)
				}
				rIdx := unmatchedResps[i]
				respHasID := ex.responses[rIdx].hasID
				for j := 0; j < numCalls; j++ {
					if matchResp[i] == j {
						continue
					}
					cIdx := unmatchedCalls[j]
					if respHasID && ex.calls[cIdx].hasID {
						continue
					}
					relax(u, callBase+j, antigravityPairCost(ex, cIdx, rIdx))
				}
			case u >= callBase && u < sink:
				j := u - callBase
				if matchCall[j] < 0 {
					relax(u, sink, zeroCost)
				} else {
					i := matchCall[j]
					relax(u, respBase+i, antigravityPairCost(ex, unmatchedCalls[j], unmatchedResps[i]).neg())
				}
			}
		}

		if !reached[sink] || !dist[sink].less(zeroCost) {
			break
		}

		for v := sink; v != source; v = prevNode[v] {
			u := prevNode[v]
			switch {
			case u >= respBase && u < callBase && v >= callBase && v < sink:
				i := u - respBase
				j := v - callBase
				matchResp[i] = j
				matchCall[j] = i
			case u >= callBase && u < sink && v >= respBase && v < callBase:
				j := u - callBase
				i := v - respBase
				if matchResp[i] == j {
					matchResp[i] = -1
				}
				if matchCall[j] == i {
					matchCall[j] = -1
				}
			case u >= groupBase && v >= respBase && v < callBase:
				g := u - groupBase
				i := v - respBase
				groupMatchedResp[g] = i
			case u >= respBase && u < callBase && v >= groupBase:
				i := u - respBase
				g := v - groupBase
				if groupMatchedResp[g] == i {
					groupMatchedResp[g] = -1
				}
			}
		}
	}

	for i, j := range matchResp {
		if j >= 0 {
			pair(unmatchedCalls[j], unmatchedResps[i])
		}
	}
}
