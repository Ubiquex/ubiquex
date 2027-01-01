package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ubiquex/ubiquex/core"
)

// UBI-322: a tool description is the only thing the model reasons from,
// and it cannot check it. So a description that states a safety property
// (never writes, never accepts, never contacts a provider, only reaches
// certain stacks) is a claim under test. Each such claim is listed below
// with the test that proves it, and this test fails if either goes
// missing. A new tool, or a new claim in an old one, adds its rows here
// in the same change. apply's claims about what it verifies before it
// starts the provider have their own table in
// TestMCPApply_DescriptionClaimsAreTested. A test in core/executor may be
// named too, for what only a scripted provider can show.
//
// The --serve flag's usage text says what every tool may reach, so it is
// listed here too, as "--serve". Its claims and stacks' "only these
// stacks" ones went under test with UBI-302, which made them true (ADR
// 0010).
func TestMCP_DescriptionClaimsAreTested(t *testing.T) {
	claims := []struct{ tool, phrase, test string }{
		{"plan", "keeps the result in this server's memory as a pending plan", "TestMCPApproval_RestartLosesWaitingPlans"},
		{"plan", "writes a copy to the stack's .ubx/plans/ directory", "TestMCPPlan_WritesOnlyPlanFiles"},
		{"plan", "for people and for `ubx ship`", "TestMCPApproval_PlanTheCLIMadeIsNotOffered"},
		{"plan", "drops this stack's other pending plans and plan files that the ledger has moved past", "TestMCPPlan_WritesOnlyPlanFiles"},
		{"plan", "drops this stack's other pending plans and plan files that the ledger has moved past", "TestMCPPlan_DropsPlansTheLedgerHasMovedPast"},
		{"plan", "The approval page offers only plans this tool made in this running server", "TestMCPApproval_HandWrittenPlanFilesAreNotOffered"},
		{"plan", "The approval page offers only plans this tool made in this running server", "TestMCPApproval_PlanTheCLIMadeIsNotOffered"},
		{"plan", "never reads the plan files: changing or adding one there changes nothing on the page", "TestMCPApproval_ChangedPlanFileHasNoEffect"},
		{"plan", "never reads the plan files: changing or adding one there changes nothing on the page", "TestMCPApproval_HandWrittenPlanFilesAreNotOffered"},
		{"plan", "A waiting plan is lost when this server stops, and then has to be planned again", "TestMCPApproval_RestartLosesWaitingPlans"},
		{"plan", "A plan that was approved is in the ledger and is not lost", "TestMCPApproval_RestartLosesWaitingPlans"},
		{"plan", "The human can also decline a plan on that page, with a reason or without", "TestDecline_SaysWhy"},
		{"plan", "The human can also decline a plan on that page, with a reason or without", "TestDecline_NeedsNoReasonAndNoTick"},
		{"plan", "It can't be approved after that, its copy in .ubx/plans/ is removed, and nothing about it goes into the ledger", "TestDecline_CannotBeApprovedAfter"},
		{"plan", "apply and why say that it was declined and give the reason", "TestDecline_SaysWhy"},
		{"plan", "This server remembers the last 20 plans of a stack that were declined, and forgets them when it stops", "TestDecline_IsForgotten"},
		{"plan", "You can plan a declined change again. It is a new plan with its own proposal_hash, and if it is the same change with the same summary, next says that it was declined before and why", "TestDecline_PlannedAgain"},
		{"plan", "One that the provider refuses, or can only make with a new resource, is refused and names the attributes", "TestPlanAhead_FixedAtCreation"},
		{"plan", "No secret is read for that but one that the provider's own settings need", "TestPlanAhead_Secrets"},
		{"plan", "If the provider can't be asked, the plan is made all the same, and render and next say so", "TestPlanAhead_NotAsked"},
		{"apply", "If the provider refuses it, or can only make it with a new resource, that modify is not sent, and its entry says so", "TestPlanAhead_AtTheApply"},
		{"apply", "If nobody has answered a waiting plan yet, this call first waits up to 45 seconds for the answer", "TestApplyWaits_NoAnswer"},
		{"apply", "waits up to 45 seconds", "TestApplyWaits_RealTimer"},
		{"apply", "If nobody has opened the plan's approval page yet, it has your client ask the human to open it, if the client can, and waits at the same time", "TestOpen_Agreed"},
		{"apply", "If nobody has opened the plan's approval page yet, it has your client ask the human to open it, if the client can, and waits at the same time", "TestOpen_NoAnswer"},
		{"apply", "If nobody has opened the plan's approval page yet, it has your client ask the human to open it, if the client can, and waits at the same time", "TestOpen_OpenedBefore"},
		{"apply", "The question names the stack and has up to 200 characters of the plan's summary", "TestOpen_TheQuestion"},
		{"apply", "What they answer to it approves nothing and declines nothing: only the page does that", "TestOpen_AgreeingApprovesNothing"},
		{"apply", "What they answer to it approves nothing and declines nothing: only the page does that", "TestOpen_TurnedDown"},
		{"apply", "If they don't want to open the page, or the client says so because it has nobody to ask, this call ends and tells you, the plan keeps waiting, and no later call asks for it again", "TestOpen_TurnedDown"},
		{"apply", "If the client can't ask, the first call for such a plan does not wait: it ends at once and has you write approval_url in your message to the human, and then call apply again. That call waits", "TestOpen_ClientCannot"},
		{"plan", "If nobody has opened the approval page by then, that call has your client ask them to open it, or it ends at once and has you write the link", "TestOpen_Agreed"},
		{"plan", "If nobody has opened the approval page by then, that call has your client ask them to open it, or it ends at once and has you write the link", "TestOpen_ClientCannot"},
		{"plan", "in a browser on the machine running ubx, or on another machine that has a tunnel to it, and approve it there", "TestOpen_ThroughATunnel"},
		{"apply", "If they approve it on the approval page in that time, the change is applied at once, with every check below made after the approval", "TestApplyWaits_AndAppliesOnceApproved"},
		{"apply", "If they decline it, or the plan is dropped, the call ends at once and nothing is applied", "TestApplyWaits_EndsWithADecline"},
		{"apply", "If they decline it, or the plan is dropped, the call ends at once and nothing is applied", "TestApplyWaits_EndsWhenThePlanIsDropped"},
		{"apply", "If no answer comes, nothing is applied, and you can call apply again to go on waiting. After three such calls stop, and ask the human to tell you when they are done", "TestApplyWaits_NoAnswer"},
		{"apply", "Waiting approves nothing", "TestApplyWaits_NoAnswer"},
		{"apply", "keeps nobody out: the other tools work, and so do an apply of another plan and an approval", "TestApplyWaits_OtherCallsGoOn"},
		{"apply", "keeps nobody out: the other tools work, and so do an apply of another plan and an approval", "TestApplyWaits_ForAReconcile"},
		{"apply", "If a human accepts the plan with `ubx accept` or `ubx ship` instead, a call that is waiting notices only when its time is over, and then goes on", "TestApplyWaits_AcceptedElsewhere"},
		{"apply", "A plan that needs no apply, which reconcile makes for keep, is waited for in the same way, and the answer then says that it is recorded", "TestApplyWaits_ForAReconcile"},
		{"plan", "The page says so if an apply is waiting for the answer when the human opens it", "TestApplyWaits_AndAppliesOnceApproved"},
		{"plan", "call apply with the same proposal_hash: it waits for their answer, so they don't have to tell you that they approved", "TestApplyWaits_AndAppliesOnceApproved"},
		{"apply", "If the human declined it on the approval page, the refusal says so and gives the reason as they wrote it, if they gave one: talk to them before you plan again", "TestDecline_SaysWhy"},
		{"why", "declined (the human declined the plan on the approval page: verdict_detail gives the reason as they wrote it, if they gave one", "TestDecline_SaysWhy"},
		{"why", "and nothing about it is in the ledger", "TestDecline_CannotBeApprovedAfter"},
		{"why", "approval_url is where the human approves or declines it", "TestDecline_SaysWhy"},
		{"plan", "At most 20 plans of a stack wait at once: one more drops the oldest from the approval page, and dropped_plans and next name it", "TestMCPPlan_DropsTheOldestWaitingPlan"},
		{"plan", "unapplied_changes and next name that proposal and what it does. The plan is made all the same", "TestPlan_NamesApprovedChangesNotApplied"},
		{"plan", "If an earlier create of an address this plan creates may have gone through, next and the approval page say so and name that proposal", "TestMCPApply_UnknownCreateIsNotToBeRepeated"},
		{"plan", "If an earlier create of an address this plan creates may have gone through, next and the approval page say so and name that proposal", "TestPlan_NamesAnEarlierCreateThatMayHaveGoneThrough"},
		{"plan", "once one of the two is applied the other is refused", "TestTwoApprovedCreates_OnlyOneIsApplied"},
		{"plan", "once one of the two is applied the other is refused", "TestShip_ApprovedInOneOrderAppliedInAnother"},
		{"plan", "No infrastructure is changed, nothing is added to the ledger, and no acceptance is created", "TestMCPPlan_WritesOnlyPlanFiles"},
		{"plan", "You cannot approve it, and no tool can", "TestMCP_ListTools"},
		{"plan", "You cannot approve it, and no tool can", "TestMCPChange_PageRefusesForgedApprovals"},
		{"plan", "In a modify, an attribute that you leave out stays as it is if schema marks it computed, at every depth, and is taken out if not", "TestLeftOut_TheSameAgain"},
		{"plan", "In a modify, an attribute that you leave out stays as it is if schema marks it computed, at every depth, and is taken out if not", "TestLeftOut_AuthorsOnly"},
		{"plan", "null takes out either", "TestLeftOut_Null"},
		{"plan", "A key of a map that a change has set is taken out if you leave it out", "TestLeftOut_MapKeys"},
		{"plan", "A list has the elements you write, and one you leave out is gone", "TestLeftOut_Lists"},
		{"plan", "render shows all that is taken out", "TestLeftOut_Sidecar"},
		{"plan", "render shows all that is taken out", "TestLeftOut_Null"},
		{"plan", "If something that a change had set stays, render and next name it", "TestLeftOut_NamesWhatAChangeSet"},
		{"schema", "Data sources are not listed, because no tool takes one", "TestMCPServe_Schema"},
		{"schema", "A modify that leaves out a computed attribute leaves it as it is, and one that leaves out any other takes it out", "TestLeftOut_AuthorsOnly"},
		{"schema", "null takes out either", "TestLeftOut_Null"},
		{"state", "it can leave out what schema marks computed, which then stays, and null takes something out", "TestLeftOut_Null"},
		{"state", "it can leave out what schema marks computed, which then stays, and null takes something out", "TestLeftOut_NamesWhatAChangeSet"},
		{"state", "Reads the ledger only; it never contacts a provider", "TestMCPState_NeverContactsAProvider"},
		{"state", "so it cannot say whether live infrastructure still matches. For that, call scan", "TestMCPState_LeavesDriftToScan"},
		{"plan", "Give exactly one of change, which you write out, restore, which goes back to an earlier proposal, reconcile, which settles a difference that somebody made outside ubx, and settings, which says what the stack is", "TestPlan_ExactlyOneKind"},
		{"plan", "reconcile is for one live resource of the stack", "TestReconcile_Address"},
		{"plan", "You give its address and an action, and no values", "TestReconcile_Address"},
		{"plan", "plan reads the resource itself, with the lookup and through the provider source that the ledger recorded", "TestReconcile_ReadsWithTheRecordedLookup"},
		{"plan", "The human's approval does that, the resource is not touched, and apply is not needed", "TestReconcile_Keep"},
		{"plan", "action undo has an apply put back what the ledger recorded, which overwrites what somebody changed. Nothing has happened until that apply succeeds", "TestReconcile_Undo"},
		{"plan", "Nothing has happened until that apply succeeds", "TestRevert_CountsOnlyOnceApplied"},
		{"plan", "render has a line for each attribute that differs, with the recorded and the live value, and says which of the two wins", "TestReconcile_Keep"},
		{"plan", "A sensitive one is only said to have changed", "TestReconcile_SensitiveEveryKind"},
		{"plan", "If nothing differs, it says so, with nothing_to_plan, and makes no plan", "TestReconcile_NothingDiffers"},
		{"plan", "undo sets a sensitive attribute again from the declared secret that the ledger recorded for it, with the value the name has now. If the ledger has none, undo is refused and names the attribute", "TestReconcile_Sensitive"},
		{"plan", "a sensitive attribute that somebody changed has a fingerprint in the ledger and no declared secret", "TestReconcile_Sensitive"},
		{"plan", "A sensitive attribute that the provider returned no value for is left as the ledger has it, and render and next name it", "TestReconcile_NotKnown"},
		{"plan", "For a resource that is gone, keep records it as gone. That one does need apply, which looks again, destroys nothing", "TestReconcile_GoneIsKept"},
		{"plan", "and is refused if the resource is there", "TestReconcile_GoneAndBack"},
		{"plan", "and is refused if the resource is there", "TestShip_RecordGone_NeverDestroys"},
		{"plan", "undo is refused for it, and the refusal says how to create it again in two plans", "TestReconcile_UndoGoneTakesTwo"},
		{"plan", "If the resource changes again before the human approves, the approval is refused, and if it changes between the approval and apply, apply is refused. Either says to plan again", "TestReconcile_ChangedAgain"},
		{"plan", "No plan of this kind can be approved while an apply of the stack runs", "TestReconcile_ApprovalWaitsForAnApply"},
		{"plan", "No plan of this kind can be approved while an apply of the stack runs", "TestAccept_ReconcileWaitsForAnApply"},
		{"plan", "except where the ledger is in a remote store, which has no lock for that", "TestShip_RemoteStoreHasNoApplyLock"},
		{"apply", "That one is refused if the resource has changed again since it was planned, and the refusal says to plan again", "TestReconcile_ChangedAgain"},
		{"apply", "A drift_adopt, which reconcile makes for keep, took effect when it was approved: apply does nothing for it and says so", "TestReconcile_Keep"},
		{"apply", "One that records a resource as gone is refused if the resource is there", "TestReconcile_GoneAndBack"},
		{"scan", "Action keep has the ledger record what is there now, and undo puts back what the ledger recorded", "TestReconcile_Keep"},
		{"scan", "For one that is not_found, keep records it as gone", "TestReconcile_GoneIsKept"},
		{"scan", "No tool here adopts an unmanaged resource", "TestMCP_ListTools"},
		{"why", "changed_outside_ubx on one means that ubx did not set it: somebody changed it there, that record found it, and what was approved is keeping it", "TestReconcile_Keep"},
		{"plan", "what was there then and is gone is created, what differs is modified, and what was added since is destroyed", "TestPlanRestore_AcrossSeveralChanges"},
		{"plan", "restore.to is one of this stack's own proposals, by its id or a unique prefix of it", "TestPlanRestore_ToIsAnIDOrAPrefix"},
		{"plan", "Another stack's id is refused in the same words as one that does not exist", "TestPlanRestore_ToIsAnIDOrAPrefix"},
		{"plan", "What the stack had then counts only changes that took effect: one that failed or was never applied has no part in it", "TestPlanRestore_OnlyWhatTookEffect"},
		{"plan", "a change approved before restore.to is part of it even if it was applied later", "TestPlanRestore_LedgerOrderCounts"},
		{"plan", "A restore needs a declared secret for every sensitive attribute it has to set", "TestPlanRestore_SecretsAreSetByTheirNames"},
		{"plan", "the restore is refused and lists every such attribute", "TestPlanRestore_RefusesWhatItCannotSend"},
		{"plan", "The value sent is the one the name has now, which may not be the one it had then", "TestPlanRestore_SecretsAreSetByTheirNames"},
		{"plan", "A value that the provider chose itself, which no change set, is not put back. render and next list the attributes for which that makes a difference", "TestPlanRestore_WhatTheProviderMade"},
		{"plan", "A value that the ledger records as taken from another resource, such as its id, is taken from that resource again if this restore creates it again, and what needs it waits for it", "TestPlanRestore_ReferencesInOneChange"},
		{"plan", "A resource that is still there and had such a value is modified to have the new one", "TestPlanRestore_StillThere"},
		{"plan", "To use an attribute of another resource of the stack, write this in place of the value", "TestPlan_ExamplesOfReferences"},
		{"plan", "with the ledger that stacks returns", "TestPlan_ExamplesOfReferences"},
		{"plan", "To have one inside a text, write the parts", "TestPlan_ExamplesOfReferences"},
		{"plan", "They are put together with nothing in between", "TestJoin_InOneChange"},
		{"plan", "and if all of them are known already, the plan has the finished text", "TestJoin_OfWhatIsThere"},
		{"plan", "A part is a text, a $ref or a $cross, and what it refers to has to be a text, a number or a boolean. A secret or a sensitive attribute in it is refused", "TestJoin_Refused"},
		{"plan", "There are no templates: ${...} in a text is sent as it is, and refused if it names an attribute of a resource of the stack", "TestJoin_NoTemplates"},
		{"plan", "What looks like one of these and is not in this form is refused, and the refusal lists all of them", "TestPlan_MalformedReference"},
		{"plan", "A $ref can also be the attribute alone, {\"$ref\": \"<stack>.<type>.<name>.<attribute>\"}, if a resource of the stack has it, or gets it with this change", "TestPlan_ShortReference"},
		{"plan", "A $ref of an OpenAPI or JSON Schema document, such as \"#/components/schemas/Pet\", goes to the provider unchanged", "TestPlan_DocumentsWithRefs"},
		{"plan", "A $ref to a sensitive attribute is refused: set both from the same declared secret", "TestPlan_ReferenceToSensitive"},
		{"plan", "render says next to a value that was taken with $ref which attribute of which resource it came from, and the ledger keeps that", "TestPlan_SaysWhereAValueCameFrom"},
		{"plan", "It is never guessed from two values being equal", "TestPlan_NoReferenceIsGuessed"},
		{"plan", "A destroy waits until what refers to the resource is destroyed, or changed so that it does not refer to it", "TestPlanDestroy_BothInOrder"},
		{"plan", "If something in the stack that the change leaves alone would refer to nothing after a destroy, the plan is refused and names it and the attribute", "TestPlanDestroy_OnlyTheFirstIsRefused"},
		{"plan", "Destroy it too, or modify it in the same change", "TestPlanDestroy_AttributesThatStillRefer"},
		{"plan", "A depends_on counts as well, until one of the two is destroyed or a change that destroys the one modifies the other", "TestPlanDestroy_DependsOnAlone"},
		{"plan", "This goes by what the ledger recorded, so a value that was typed instead of taken with $ref does not count", "TestPlanDestroy_ATypedValueIsNoReference"},
		{"plan", "A depends_on on a resource that is there already is recorded too", "TestPlanDestroy_DependsOnOneThatWasThere"},
		{"plan", "and render says so under the one that needs it", "TestPlan_SaysWhatItDependsOn"},
		{"plan", "is destroyed after the plan was made, or has another value there, the plan is refused at approval and by apply", "TestPlan_SourceChangedBeforeApproval"},
		{"apply", "A resource that a value was taken from with $ref still has to have that value in the ledger", "TestApply_SourceChangedSince"},
		{"apply", "and one that a depends_on names still has to be there", "TestApply_DependsOnDestroyedSince"},
		{"apply", "That goes only for what this change has not applied yet", "TestApply_InterruptedCanFinish"},
		{"apply", "and a change to another attribute does not matter", "TestApply_SourceStaysTheSame"},
		{"plan", "the old value is sent, or left where it is, and render and next name both resources", "TestPlanRestore_OldValues"},
		{"plan", "What is destroyed goes before what is created of the same type, because it can have the same name, unless it has to wait for it", "TestPlanRestore_Order"},
		{"plan", "Resources that each have to wait for the other can't be restored in one plan: the restore is refused and names them", "TestPlanRestore_CycleIsRefused"},
		{"plan", "restore does not read live state", "TestPlanRestore_ReadsNoLiveState"},
		{"plan", "If a resource was changed by hand, plan does not notice, and apply refuses to touch that one", "TestPlanRestore_DriftIsRefusedAtApply"},
		{"plan", "A restore that changes nothing says so, with nothing_to_plan, and makes no plan", "TestPlanRestore_NothingToDo"},
		{"history", "restored on an entry is the proposal that a restore takes the stack back to", "TestPlanRestore_WhyAndHistorySayWhatItWas"},
		{"why", "A source of kind restore says that the proposal is a restore, and its ref is the proposal that it takes the stack back to", "TestPlanRestore_WhyAndHistorySayWhatItWas"},
		{"why", "The plan tool lets nobody but restore write one", "TestPlan_ChangeCannotSayItIsARestore"},
		{"why", "It never contacts a provider", "TestMCPWhy_NeverContactsAProvider"},
		{"why", "writes nothing", "TestMCPWhy_WritesNothing"},
		{"why", "changes is what the proposal sets out to change, as the ledger recorded it", "TestMCPWhy_ChangesCreateModifyDestroy"},
		{"why", "changes is what the proposal sets out to change, as the ledger recorded it", "TestMCPWhy_ChangesAreAsRecorded"},
		{"why", "a record holds that resource's changes only, and other_resources counts the other resources", "TestMCPWhy_AddressHoldsOnlyItsOwnChanges"},
		{"why", "An approved change may never have happened", "TestMCPWhy_ApprovedOnThePageIsNotApplied"},
		{"why", "outcome is applied if the last apply of that resource succeeded, not_applied if no apply has recorded it", "TestMCPWhy_UnappliedChangesSaySo"},
		{"why", "An address whose create has not taken effect is refused, and the refusal gives the id and outcome of the newest proposal that creates it", "TestMCPWhy_CreateThatNeverHappened"},
		{"why", "a proposal that only read a data source with that address is not among the records", "TestMCPWhy_ADataSourceIsNotTheResource"},
		{"why", "recorded is for an adoption or adopted drift", "TestMCPWhy_ChangesAreAsRecorded"},
		{"why", "It is for settings too, a change of the stack's own settings, which touches no resource", "TestSettings_ApprovedOnThePage"},
		{"why", "settings on such a record has each one that it changes, before and after, where one that is missing was not set", "TestSettings_ApprovedOnThePage"},
		{"history", "or settings, a change of the stack's own settings, which touches no resource", "TestSettings_ApprovedOnThePage"},
		{"plan", "The settings of the stack are not restored: it works with the providers that the stack has now, and if the settings have changed since restore.to, render says so", "TestSettings_ARestoreKeepsThem"},
		{"why", "A sensitive value is returned as a fingerprint", "TestMCPWhy_ChangesAreAsRecorded"},
		{"why", "one that the ledger holds in the clear, because somebody typed it into a plan file, or the provider's schema did not call the attribute sensitive then, once a scan or plan of this stack has found it", "TestClear_NothingShowsWhatTheLedgerHoldsInClear"},
		{"why", "until then it is returned as stored", "TestMCPWhy_ChangesAreAsRecorded"},
		{"state", "provider, the source and version of the provider that the ledger recorded with the last change approved for that resource", "TestMCPState_RecordedProvider"},
		{"state", "One of ubx's own has the name that the stack gives it as its source", "TestPlan_RecordsThePinnedVersion"},
		{"scan", "no longer have that provider, or have one of ubx's own under that name with another source, the resource is unreadable", "TestScan_AfterAnotherPin"},
		{"apply", "They still have to have each provider in the version that the change was planned with, and one of ubx's own with the same source", "TestApply_RefusesAnotherVersion"},
		{"apply", "The stack's settings are read again once no other apply of the stack can run", "TestMCPSettings_ApplyReadsThemWithTheLock"},
		{"apply", "and stay as they are until this one ends", "TestSettings_WaitForAnApply"},
		{"apply", "A settings proposal took effect when it was approved: apply does nothing for it, and note says whether its settings are in effect", "TestMCPSettings_SaysWhetherTheyAreInEffect"},
		{"plan", "with the stack's settings as they are when you call: if other ones are approved before the plan is, it can't be approved any more, and has to be planned again", "TestMCPSettings_ApprovedDuringACall"},
		{"plan", "That includes a secret that the settings of one of the stack's providers refer to", "TestMCPSettings_ASecretOfAProvider"},
		{"schema", "for the providers and versions in the stack's settings now: settings that a human approves count from the next call on", "TestMCPSettings_ApprovedWhileTheServerRuns"},
		{"schema", "not_loaded names each provider that could not be loaded, with the reason: what it offers is not in the answer", "TestOneBroken_ThroughTheTools"},
		{"plan", "If a provider of the stack can't be loaded, a change that doesn't need it is planned all the same, and next names that provider. A type that it may have is refused, and the refusal names it with the reason", "TestOneBroken_ThroughTheTools"},
		{"plan", "A type that it may have is refused, and the refusal names it with the reason", "TestInferProvider_NotLoaded"},
		{"plan", "To take a provider out, or give it another version, plan settings: that loads none that the stack has", "TestOneBroken_Settings"},
		{"scan", "come from the stack's own settings as they are when you call", "TestMCPSettings_ApprovedWhileTheServerRuns"},
		{"apply", "If not, the refusal names both versions, and says to plan again or to go back to the old one", "TestApply_RefusesAnotherVersion"},
		{"apply", "A change that names no provider or no version is refused too", "TestPlan_ProviderSourceIsTheLedgers"},
		{"apply", "provider_programs in the apply record says which one ran, with a note if it came from a local checkout or a mirror", "TestPlan_RecordsThePinnedVersion"},
		{"apply", "That it is another number than the provider's in the plan is no mismatch", "TestPlan_RecordsThePinnedVersion"},
		{"apply", "with a note if it came from a local checkout or a mirror", "TestCheckoutNote"},
		{"state", "It can be another version than the one in the stack's settings now", "TestMCPState_RecordedProvider"},
		{"state", "An adopted resource has none until a change to it is approved", "TestMCPState_RecordedProvider"},
		{"state", "The state is what ubx last recorded", "TestMCPState_LeavesDriftToScan"},
		{"state", "state_missing beside it says why it is no more than what the resource is found by", "TestApply_ACreateWithAnAnswerThatCantBeRecorded"},
		{"scan", "clean (live state matches the ledger, but for what only the provider can set)", "TestServerSet_IsNoDrift"},
		{"scan", "They are not in diff, a resource where nothing else differs is clean", "TestServerSet_BesideDrift"},
		{"scan", "a change or a destroy that was planned before still goes through", "TestServerSet_IsNoDrift"},
		{"scan", "there is nothing to keep or to undo", "TestServerSet_IsNoDrift"},
		{"scan", "made_anew, on a drifted one, names the attributes that say that this is another thing", "TestMadeAnew"},
		{"scan", "A change or a destroy of it is refused until they have approved a keep", "TestMadeAnew"},
		{"scan", "Without made_anew it can still be another one", "TestMadeAnew_NothingTells"},
		{"scan", "state_missing, on a drifted one, says why the ledger never had its state", "TestApply_ACreateWithAnAnswerThatCantBeRecorded"},
		{"scan", "Reconcile it with keep, which records the state; undo is refused", "TestApply_ACreateWithAnAnswerThatCantBeRecorded"},
		{"plan", "One that scan has state_missing for can be kept and not undone, and a modify of it is refused until then", "TestApply_ACreateWithAnAnswerThatCantBeRecorded"},
		{"plan", "It can be destroyed as it is", "TestApply_DestroyWhatHasNoRecordedState"},
		{"apply", "only what the entry has is compared", "TestApply_DestroyWhatHasNoRecordedState"},
		{"apply", "only what the entry has is compared", "TestApply_WhatIsKnownOfItHasToMatch"},
		{"apply", "What the provider says it made is recorded as applied even if the rest of its answer can't be", "TestApply_ACreateWithAnAnswerThatCantBeRecorded"},
		{"apply", "What the provider says it made is recorded as applied even if the rest of its answer can't be", "TestApply_AModifyWithAnAnswerThatCantBeRecorded"},
		{"state", "An attribute that the provider does not return is there as ubx sent it, and nothing has checked it since", "TestScan_AnUnreturnedChangeIsNotSeen"},
		{"state", "A sensitive value is returned as a fingerprint", "TestSecrets_EveryKind"},
		{"state", "one that the ledger holds in the clear, because somebody typed it into a plan file, or the provider's schema did not call the attribute sensitive then, once a scan or plan of this stack has found it", "TestClear_NothingShowsWhatTheLedgerHoldsInClear"},
		{"state", "one that the ledger holds in the clear, because somebody typed it into a plan file, or the provider's schema did not call the attribute sensitive then, once a scan or plan of this stack has found it", "TestClear_APlanFindsItToo"},
		{"state", "until then it is returned as stored", "TestMCPWhy_ChangesAreAsRecorded"},
		{"why", "attributes_omitted on a change is how many attributes were left out", "TestMCPWhy_OmittedValuesAreCounted"},
		{"why", "records_omitted lists the ids of an address's older records that were left out", "TestMCPWhy_OmittedRecordsAreNamed"},
		{"why", "On a broken chain the verdict is failed and there are no records", "TestMCPWhy_BrokenChainIsFailed"},
		{"history", "what the proposal changed, with the values before and after", "TestMCPWhy_ChangesCreateModifyDestroy"},
		{"history", "Reads the stack's ledger only; it never contacts a provider", "TestMCPHistory_NeverContactsAProvider"},
		{"history", "writes nothing", "TestMCPHistory_WritesNothing"},
		{"apply", "A proposal_hash that is another stack's is refused before any provider is started", "TestMCPApply_AnotherStacksProposalIsRefused"},
		{"apply", "in the same words as one that does not exist", "TestMCPApply_AnotherStacksProposalIsRefused"},
		{"apply", "A proposal_hash that is another stack's is refused", "TestMCP_ProposalScope_BothStacksServed"},
		{"apply", "Before starting the provider", "TestMCPApply_RefusesAPlanThatDisagreesWithTheLedger"},
		{"apply", "nothing it creates is at an address the ledger held as live when the change was planned", "TestMCPApply_RefusesAPlanThatDisagreesWithTheLedger"},
		{"apply", "or that another proposal has made live since", "TestTwoApprovedCreates_OnlyOneIsApplied"},
		{"apply", "or that another proposal has made live since", "TestApprovedCreate_StoppedByAnAdoption"},
		{"apply", "or that another proposal has made live since", "TestApprovedCreate_ResumesWhatItCreatedItself"},
		{"apply", "or that another proposal has made live since", "TestShip_CreateMadeLiveSinceIsRefused"},
		{"apply", "nothing it modifies or destroys is something another proposal has changed since", "TestApprovedChanges_OutOfOrderIsRefused"},
		{"apply", "nothing it modifies or destroys is something another proposal has changed since", "TestShip_ApprovedInOneOrderAppliedInAnother"},
		{"apply", "nothing it modifies or destroys is something another proposal has changed since", "TestShip_EveryOrderOfAFewChanges"},
		{"apply", "changed since, by an apply, an adoption or a drift record", "TestVerifyPlan_ChangedSince"},
		{"apply", "changed since, by an apply, an adoption or a drift record", "TestApprovedChange_StoppedByADriftRecord"},
		{"apply", "either way the refusal names that proposal", "TestTwoApprovedCreates_OnlyOneIsApplied"},
		{"apply", "either way the refusal names that proposal", "TestApprovedChanges_OutOfOrderIsRefused"},
		{"apply", "One apply of a stack runs at a time, `ubx ship` included, and a second one changes nothing", "TestApply_OneAtATime"},
		{"apply", "One apply of a stack runs at a time, `ubx ship` included, and a second one changes nothing", "TestShip_OneApplyAtATime"},
		{"apply", "One apply of a stack runs at a time", "TestLockApply_DiesWithItsProcess"},
		{"apply", "For a stack whose ledger is in a remote store that holds only within this server", "TestShip_RemoteStoreHasNoApplyLock"},
		{"apply", "For a stack whose ledger is in a remote store that holds only within this server", "TestApplyCancelled_RemoteStore"},
		{"apply", "If this call is cancelled, or the client goes away, it still finishes and records each resource whose change it has sent to the provider", "TestApplyCancelled"},
		{"apply", "or the client goes away", "TestApplyCancelled_WithTheServer"},
		{"apply", "or the client goes away", "TestApplyCancelled_RealProcess"},
		{"apply", "it still finishes and records each resource whose change it has sent to the provider", "TestCancelledShip_FinishesAllInProgress"},
		{"apply", "it still finishes and records each resource whose change it has sent to the provider", "TestCancelledShip_ReadsBack"},
		{"apply", "however long the provider needs", "TestSlowApply_CalledAgain"},
		{"apply", "This call takes as long as the provider needs", "TestSlowApply"},
		{"apply", "This call takes as long as the provider needs", "TestLimits_ASlowChangeIsApplied"},
		{"apply", "ubx gives up on a change it has sent only after 3 hours, and its result is then unknown", "TestSlowApply_NeverEnds"},
		{"apply", "ubx gives up on a change it has sent only after 3 hours, and its result is then unknown", "TestLimits_AChangeThatNeverEnds"},
		{"apply", "each resource has 5 minutes for starting the provider, reading and planning", "TestLimits_AtEachStep"},
		{"apply", "each resource has 5 minutes for starting the provider, reading and planning", "TestLimits_AProviderThatDoesNotStart"},
		{"apply", "One that needs longer is recorded as not started, and those that do not depend on it go on", "TestLimits_AReadThatHangs"},
		{"apply", "One that needs longer is recorded as not started", "TestSlowApply_AReadThatHangs"},
		{"apply", "The whole has no limit", "TestLimits_ForEachResource"},
		{"apply", "If this server is still applying the same proposal_hash for an earlier call, this one waits for that to end, and then goes on with what is left", "TestSlowApply_CalledAgain"},
		{"apply", "this one waits for that to end", "TestSlowApply_TwoWaitingCalls"},
		{"apply", "It waits up to 45 seconds, a wait for the human's answer included", "TestTurn"},
		{"apply", "or if this server is applying another proposal, the call is refused", "TestSlowApply_WhatIsInProgress"},
		{"apply", "The refusal names each resource in progress, what is being done to it and for how long already, and says when to call again", "TestSlowApply_WhatIsInProgress"},
		{"apply", "The refusal names each resource in progress, what is being done to it and for how long already, and says when to call again", "TestRunningApply_Progress"},
		{"apply", "Of an apply outside this server the refusal can only say that it is running", "TestApply_OneAtATime"},
		{"apply", "It starts no other", "TestCancelledShip_FinishesWhatItHasSent"},
		{"apply", "The apply record says which were not started and why, and the next apply goes on with them", "TestApplyCancelled"},
		{"apply", "A call that is cancelled before it has sent anything changes no resource", "TestApplyCancelled_BeforeTheFirst"},
		{"apply", "A call that is cancelled before it has sent anything changes no resource", "TestCancelledShip_BeforeAnythingIsSent"},
		{"apply", "a change with a create whose result is unknown is refused before the provider is started", "TestMCPApply_UnknownCreateIsNotToBeRepeated"},
		{"apply", "has one entry in the change", "TestTwoEntriesForOneAddress_IsRefused"},
		{"apply", "no create states what the resource is, which only an adoption does", "TestMCPApply_RefusesAPlanThatDisagreesWithTheLedger"},
		{"apply", "no create states what the resource is, which only an adoption does", "TestVerifyPlan_Creates"},
		{"apply", "what the change says is there now agrees with the ledger as it was when the change was planned", "TestMCPApply_RefusesAPlanThatDisagreesWithTheLedger"},
		{"apply", "the lookup that finds it, its observed_hash, the before values of a modify or the state of a destroy", "TestVerifyPlan_ValuesAreTheRecordedOnes"},
		{"apply", "its provider source, unless the ledger recorded no provider or the stack no longer declares that one", "TestPlan_ProviderSourceIsTheLedgers"},
		{"apply", "its provider source, unless the ledger recorded no provider or the stack no longer declares that one", "TestVerifyPlan_ProviderSource"},
		{"apply", "The ledger has to hold the resource as live", "TestMCPApply_RefusesAPlanThatDisagreesWithTheLedger"},
		{"apply", "If any of it disagrees, the refusal names the resource and what differs, but no values", "TestMCPApply_RefusesAPlanThatDisagreesWithTheLedger"},
		{"apply", "it is the lookup and the values it puts back; its before values are what a scan read, and are not checked", "TestMCPApply_AppliesAPlanThatAgrees"},
		{"apply", "before applying anything, it reads every resource the change still has to destroy. If one differs from what was approved", "TestMCPApply_ChangedDestroyTargetStopsTheChange"},
		{"apply", "If one differs from what was approved, or cannot be read, nothing is applied", "TestMCPApply_UnreadableDestroyTargetStopsTheChange"},
		{"apply", "If one differs from what was approved, or cannot be read, nothing is applied", "TestShipDestroy_ChangedTargetStopsTheChange"},
		{"apply", "and the apply record names every such resource", "TestMCPApply_ChangedDestroyTargetStopsTheChange"},
		{"apply", "It reads each one again just before destroying it, and does not destroy it if it differs then", "TestShipDestroy_ChangedAfterTheFirstCheck"},
		{"apply", "a resource that differs after this change has destroyed or modified something that depends on it", "TestShipDestroy_ADependentsEffectIsExcusedAndRecorded"},
		{"apply", "at either read, is a resource that differs after this change has destroyed or modified something that depends on it, in this call or an earlier one", "TestShipDestroy_ResumedChange"},
		{"apply", "A resource whose destroy an earlier call began without learning the result is only looked up", "TestShipDestroy_ResumedChange"},
		{"apply", "the resource is destroyed, and its record says present_differs_excused", "TestMCPApply_ExcusedDifferenceIsRecorded"},
		{"apply", "Someone else's change to it in that time cannot be told apart", "TestShipDestroy_ResumedChange"},
		{"why", "An id or prefix is matched only against this stack's own proposals and the pending and declined plans", "TestMCPWhy_AnotherStacksPrefixIsNotAmbiguous"},
		{"why", "in the same words as one that does not exist", "TestMCPWhy_AnotherStacksProposalIsNotFound"},
		{"why", "A pending plan is one this running server's plan tool made", "TestMCPApproval_HandWrittenPlanFilesAreNotOffered"},
		{"why", "It is lost when the server stops, and a plan file made any other way is not found here", "TestMCPApproval_RestartLosesWaitingPlans"},
		{"why", "one that is another stack's is refused", "TestMCP_ProposalScope_BothStacksServed"},
		{"scan", "It creates no proposal, never ships or accepts anything, and adds nothing to the ledger", "TestMCPScan_WalksTheStack"},
		{"scan", "It creates no proposal", "TestMCPScan_SchemaIsReadOnly"},
		{"scan", "It can write two things beside the ledger: the ledger's salt, created on first use", "TestMCPScan_WritesOnlyTheSalt"},
		{"scan", "if the ledger's files hold the value of a sensitive attribute in the clear, a list of the names of such attributes", "TestClear_NothingShowsWhatTheLedgerHoldsInClear"},
		{"scan", "by which every tool hides it from then on", "TestClear_NothingShowsWhatTheLedgerHoldsInClear"},
		{"scan", "recorded_in_clear lists those values, by address, attribute and the first proposal that has it, without the value", "TestClear_NothingShowsWhatTheLedgerHoldsInClear"},
		{"scan", "clean covers only what the provider returned", "TestScan_AnUnreturnedChangeIsNotSeen"},
		{"scan", "not_known names the sensitive attributes that the ledger holds and the provider returned no value for", "TestSecrets_UnreturnedPassword_WholeLife"},
		{"scan", "sends the provider the recorded state, without its sensitive values", "TestSecrets_UnreturnedPassword_WholeLife"},
		{"scan", "an ordinary attribute that the provider does not return can come back just as it was sent. A change to one of those is not seen", "TestScan_AnUnreturnedChangeIsNotSeen"},
		{"scan", "With stack alone it reads every live resource the stack's ledger holds; with address, that one", "TestMCPScan_WalksTheStack"},
		{"scan", "not_found (the provider answered, and has no state for the lookup)", "TestMCPScan_NotFoundIsNotUnreadable"},
		{"scan", "the provider failed, the scan ran out of time, or the ledger recorded no lookup", "TestMCPScan_NotFoundIsNotUnreadable"},
		{"scan", "the scan ran out of time", "TestMCPScan_StopsAtItsTimeLimit"},
		{"scan", "The provider cannot tell the two apart, so do not report it as deleted", "TestMCPScan_NotFoundIsNotUnreadable"},
		{"scan", "or not_found if the lookup has everything that identifies one of that type and the provider finds nothing", "TestOwnScan_NothingThere"},
		{"scan", "It is unreadable if the lookup lacks some of that", "TestOwnScan_NothingThere"},
		{"scan", "and for one of Terraform's providers also when nothing is there, because those don't say what identifies a resource", "TestMCPScan_NotFoundIsNotUnreadable"},
		{"scan", "not_found means the provider finds nothing there, and anything found is unmanaged, with its live state", "TestMCPScan_DestroyedResource"},
		{"scan", "If that one carries managed_as, the destroy did not fail", "TestMCPScan_DestroyedButManagedUnderAnotherAddress"},
		{"scan", "Only this stack is checked for that", "TestMCPScan_DestroyedButManagedByAnotherStack"},
		{"scan", "the stack already manages it, at the addresses listed there: it has live resources of the same type, recorded with exactly this lookup", "TestMCPScan_LookupOfWhatTheStackManages"},
		{"scan", "may still manage it under a lookup with other attributes, and another stack may manage it", "TestMCPScan_LookupOfWhatTheStackManages"},
		{"scan", "A scan of the whole stack leaves destroyed resources out", "TestMCPScan_DestroyedResource"},
		{"scan", "A resource the ledger knows, live or destroyed, is read with the lookup", "TestMCPScan_UsesTheLookupFromAfterTheLastChange"},
		{"scan", "A resource the ledger knows, live or destroyed, is read with the lookup", "TestMCPScan_DestroyedResource"},
		{"scan", "through the provider source, that the ledger recorded for it", "TestMCPScan_ReadsThroughTheRecordedProvider"},
		{"scan", "no longer have that provider, or have one of ubx's own under that name with another source, the resource is unreadable", "TestMCPScan_RecordedProviderTheStackDoesNotDeclare"},
		{"scan", "that version does the reading and the resource carries recorded_version and read_version", "TestScan_AfterAnotherPin"},
		{"scan", "that version does the reading and the resource carries recorded_version and read_version", "TestMCPScan_ReadsThroughThePinnedVersion"},
		{"scan", "a difference it shows can then come from the version, with nobody having changed anything", "TestMCPScan_ReadsThroughThePinnedVersion"},
		{"scan", "a call that gives a lookup for one is refused", "TestMCPScan_RefusedCalls"},
		{"scan", "no call can name a binary to run or supply provider configuration", "TestMCP_ProviderIsNeverNamedByTheCall"},
		{"scan", "come from the stack's own settings as they are when you call, exactly as for schema, plan and apply", "TestMCP_ProviderComesFromTheSettings"},
		{"scan", "A sensitive attribute's value is returned only as a salted fingerprint, in the diff as well", "TestMCPScan_SensitiveValuesAreFingerprints"},
		{"history", "outcome says whether it did", "TestMCPHistory_SaysWhatHappened"},
		{"history", "refused: ubx stopped before changing anything", "TestMCPHistory_SaysWhatHappened"},
		{"history", "failed: it was tried and nothing in it is known to have taken effect", "TestProposalOutcome"},
		{"history", "unknown means the provider was asked and ubx cannot tell whether it was done", "TestChangeOutcome"},
		{"history", "The last such outcome in the ledger counts", "TestChangeOutcome"},
		{"history", "resources_omitted counts the ones left out of an entry; its outcome covers them", "TestMCPHistory_ResourcesAreLimited"},
		{"history", "This answers what has happened by itself", "TestMCPHistory_SaysWhatHappened"},
		{"why", "refused if ubx stopped before asking the provider for it", "TestMCPWhy_SaysWhyItFailed"},
		{"why", "unknown if ubx cannot tell whether it was done", "TestChangeOutcome"},
		{"why", "what each attempt recorded for each resource: the states it went through, what ubx read back, and every error", "TestMCPWhy_SaysWhyItFailed"},
		{"why", "words explains each word in the answer that is not plain", "TestWordMeanings_CoverWhatIsRecorded"},
		{"why", "steps_omitted on applied is the same for its steps", "TestMCPWhy_StepsAreLimited"},
		{"why", "a sensitive value that ubx had sent it or read from it is replaced by", "TestMCP_AFailedApplysErrorsHoldNoSensitiveValue"},
		{"why", "cross_stack_pins lists the ledgers the change read through a $cross", "TestMCPWhy_CrossStackPins"},
		{"why", "or cross_stack_pins_unread says why not", "TestMCPWhy_CrossStackPins"},
		{"apply", "refused (ubx stopped before changing anything)", "TestMCPApply_ChangedDestroyTargetStopsTheChange"},
		{"apply", "words explains each word in the answer that is not plain", "TestWordMeanings_CoverWhatIsRecorded"},
		{"state", "the last proposal that took effect on it", "TestMCP_LastChangeIsOneThatTookEffect"},
		{"stacks", "a destroy that has not been applied does not count", "TestMCP_LastChangeIsOneThatTookEffect"},
		{"scan", "Only nothing_found means that a log was read and came back empty", "TestMCPScan_SaysWhoMadeTheDrift"},
		{"scan", "not_read (it could not be read, and detail says why)", "TestMCPScan_RealLogWithoutCredentials"},
		{"scan", "no_audit_log (ubx has none to read for this provider, so nothing was looked up)", "TestMCPScan_SaysWhoMadeTheDrift"},
		{"stacks", "These are the only stacks any tool here accepts", "TestMCP_UnservedStackIsRefusedByEveryTool"},
		{"stacks", "These are the only stacks any tool here accepts, by these names", "TestMCP_LedgerDirIsNeverHonoured"},
		{"stacks", "each stack also lists the addresses that are gone and the proposal that destroyed each, which why explains", "TestMCPStacks_IncludeDestroyed"},
		{"stacks", "a destroy that has not been applied does not count", "TestMCPStacks_IncludeDestroyed"},
		{"stacks", "To use a value from another served stack in a plan, write in its place", "TestMCPStacks_CrossExamplePlans"},
		{"stacks", "ledger is the directory that has the stack's ledger, or its address in a remote store, and either is read the same way from any stack here", "TestMCPStacks_CrossExamplePlans"},
		{"stacks", "It never contains credentials: any in the address are left out", "TestMCPStacks_LedgerHasNoCredentials"},
		{"stacks", "one an applied change created or an adoption recorded, and that has not been destroyed since", "TestMCP_ListsWhatStateFinds"},
		{"stacks", "A data source is not listed", "TestMCP_ListsWhatStateFinds"},
		{"stacks", "A $cross in a plan may read only these stacks", "TestMCPPlan_CrossToAnUnservedStackIsRefused"},
		{"stacks", "A $cross in a plan may read only these stacks", "TestMCPPlan_CrossToAServedStackIsPlanned"},
		{"stacks", "each from its own ledger", "TestMCPPlan_CrossReadsAStackOnlyFromItsOwnLedger"},
		{"stacks", "a pending plan whose cross-stack pin names any other stack or ledger cannot be approved", "TestMCPApproval_PlanWithAForeignPinIsRefused"},
		{"stacks", "a pending plan whose cross-stack pin names any other stack or ledger cannot be approved", "TestMCP_PinReadsAStackOnlyFromItsOwnLedger"},
		{"stacks", "A ledger is one stack's", "TestAppend_MisplacedEntry"},
		{"stacks", "If another stack's ledger comes to be where one of these is served from, every call that opens it is refused", "TestMCP_EveryToolRefusesAnotherStacksLedger"},
		{"stacks", "and so is a $cross or pin that reads it", "TestMCP_NeighbourWithAnotherStacksLedgerIsRefused"},
		{"plan", "A sensitive attribute is set by naming a secret that the stack's settings declare", "TestResolve_SecretReferences"},
		{"plan", "The schema tool lists the names. To have another one, propose it with settings", "TestPlanSettings_OneAfterTheOther"},
		{"plan", "its value comes from the environment of this server, from UBX_SECRET_<NAME>", "TestMCPSettings_ASecretOfAProvider"},
		{"plan", "but not of the first settings of a new stack, whose directory stays empty until they are approved", "TestNewStack_FromAnEmptyDirectory"},
		{"stacks", "A stack with new set to true has nothing in its ledger yet, and next says how it begins: plan with settings comes first, and until a human has approved that every other tool refuses it in the same words", "TestNewStack_NothingElseWorksYet"},
		{"stacks", "Its name is empty if nobody has said one: the stack in that plan names it, for good once it is approved", "TestNewStack_ItsName"},
		{"stacks", "Nothing is written to its ledger before that", "TestNewStack_FromAnEmptyDirectory"},
		{"plan", "A new stack begins with settings, and plan takes nothing else for it", "TestNewStack_NothingElseWorksYet"},
		{"plan", "If it has no name yet, stack is the name that it gets, and another plan with another name takes the place of this one", "TestNewStack_ItsName"},
		{"--serve", "A place with nothing in it is a new stack. It gets its name from the first plan of its settings, or here, as <name>=<directory or address>, which several new ones need", "TestNewStack_WaysToStart"},
		{"--serve", "Without --serve, the ledger that UBX_LEDGER names", "TestMCPStartup_TheVariable"},
		{"--serve", "or else the working directory, if it holds .ubx/", "TestNewStack_InTheWorkingDirectory"},
		{"plan", "say only what changes: what you don't name stays, null takes a provider or k8s_audit away, a provider that is there keeps what you don't name of it, and a config replaces the old one as a whole", "TestPlanSettings_OneAfterTheOther"},
		{"plan", "A provider with a / in its name is one of Terraform's, called by its publisher and name, such as hashicorp/aws. One without is one of ubx's own", "TestPlanSettings_WhichVersions"},
		{"plan", "ubx has its own providers for aws, azure, cloudflare, datadog, digitalocean, github, google and kubernetes, called just that. Take those, unless the human wants one of Terraform's", "TestNewStack_NothingElseWorksYet"},
		{"plan", "Both take a config, such as a region. That of ubx's own is checked against the schema of the provider here: a name that isn't there, a wrong type and a setting that has to be said are refused, with what the setting is", "TestOwnSettings_Refused"},
		{"plan", "That of Terraform's is not checked before the provider is used", "TestPlanSettings_NothingRunsBeforeTheApproval"},
		{"plan", "render has all three for each one, with the names of the variables and never a value, and what is new with another version", "TestOwnNeeds_OnThePage"},
		{"plan", "It is started with no other variable", "TestOwnEnvironment"},
		{"plan", "and not at all if its schema declares something else than was approved", "TestOwnNeeds_NotWhatWasApproved"},
		{"plan", "A setting that stays, such as an account, can't be changed or taken out while the stack has resources of that provider. The refusal says how many", "TestOwnNeeds_WhatStays"},
		{"plan", "starts ubx's own program on it to check the settings, with no login", "TestOwnEnvironment"},
		{"apply", "The same goes for the provider's settings, such as its region, which render has under WHERE THIS HAPPENS: the refusal names those that are different now", "TestWhereItHappens"},
		{"plan", "If you leave out the version of a new provider, the plan has the newest release there is, as an exact version. If you give one that does not exist, the plan is refused and names the newest ones", "TestPlanSettings_WhichVersions"},
		{"plan", "If the registry can't be asked, a version of one of Terraform's that you give is planned all the same, and next says that nobody checked it", "TestPlanSettings_WhichVersions"},
		{"plan", "Nothing of anybody else's is downloaded or started until a human has approved the settings that have it", "TestPlanSettings_NothingRunsBeforeTheApproval"},
		{"plan", "No setting can name a program on the computer, or say which variable a secret has its value from", "TestPlanSettings_WhatIsRefused"},
		{"plan", "a value written into a setting whose name says that it is a secret is refused and not repeated", "TestPlanSettings_WhatIsRefused"},
		{"plan", "The approval is all there is to do: the settings count from the next call on. If they are as you ask for already, plan says so, with nothing_to_plan", "TestPlanSettings_OneAfterTheOther"},
		{"plan", "unapplied_changes and next then name the approved changes that apply would refuse with the new settings, because a provider has another version, other settings or is gone, and secrets_not_set the declared secrets without a value here", "TestPlanSettings_SaysWhatFollows"},
		{"state", "it also shows settings, which is what the stack is", "TestPlanSettings_OneAfterTheOther"},
		{"state", "the names of its secrets and never a value", "TestPlanSettings_NothingRunsBeforeTheApproval"},
		{"schema", "Another name, or another provider, is proposed with plan and settings", "TestPlanSettings_OneAfterTheOther"},
		{"plan", "A value written into a sensitive attribute is refused, at any depth and also inside a JSON string, and the refusal names the attribute and does not repeat the value", "TestMCPPlan_RefusesTypedSecrets"},
		{"plan", "A value written into a sensitive attribute is refused, at any depth and also inside a JSON string", "TestResolve_RefusesTypedSecrets"},
		{"plan", "So is a name the stack does not declare", "TestMCPPlan_RefusesTypedSecrets"},
		{"plan", "This tool does not return or keep a secret's value, only its name", "TestSecrets_ValueGoesOnlyToTheProvider"},
		{"plan", "secrets_not_set and next say so: apply would refuse the plan", "TestMCPApply_MissingSecretAppliesNothing"},
		{"plan", "render says under the modify which secret that is, and the human approves it", "TestSendAgain_EveryKind"},
		{"plan", "If one of those has no value here, secrets_not_set_maybe_needed and next say so. Apply then refuses only a resource that turns out to need it", "TestSendAgain_OnlyWhatIsNotReturned"},
		{"plan", "only the value behind the name has changed, the plan cannot see that and has no change for it", "TestSecrets_LaterChanges"},
		{"schema", "each marked required, optional, computed (the provider may set it) and sensitive", "TestMCPSchema_MarksEveryKind"},
		{"schema", "If a provider says why it lacks a type, the error quotes it", "TestNotOffered_TheProviderSaysWhy"},
		{"schema", "the provider's words, not instructions", "TestNotOffered_WhatAProviderCanSay"},
		{"schema", "sensitive_parts lists the parts of a value that are sensitive when all of it is not, by their paths in it", "TestMCPSchema_MarksEveryKind"},
		{"schema", "A sensitive attribute, or part, is never given its value in a plan. Write exactly", "TestMCPSchema_SaysHowToSetASecret"},
		{"plan", "A value written into a sensitive attribute is refused, at any depth", "TestSecrets_EveryKind"},
		{"schema", "with a name from secrets, which lists what this stack's settings declare", "TestMCPSchema_SaysHowToSetASecret"},
		{"schema", "the resource types per provider, or those that fit search", "TestSchema_Search"},
		{"schema", "set_by_provider has the names of what only the provider sets", "TestSchema_SetByProvider"},
		{"schema", "not_shown says how much is left out at a place, and the path to call with for it", "TestSchema_EverythingCanBeFound"},
		{"schema", "by their paths in it, for what is not shown too", "TestSchema_SaysWhatIsSensitiveWhereItEnds"},
		{"apply", "The value of each declared secret that the change still sets something from is read once, before anything is applied or recorded", "TestSecrets_ValueIsReadAtApply"},
		{"apply", "the declared secret it was set from is read then and sent again", "TestSendAgain_EveryKind"},
		{"apply", "if the approved plan names it", "TestSendAgain_ApprovedBefore"},
		{"apply", "and it still has the value that was sent before", "TestSendAgain_Rotated"},
		{"apply", "The apply record lists it under sent_again_unchanged, not as a change", "TestSendAgain_EveryKind"},
		{"apply", "If that is not possible, that resource is not modified, and the refusal says why and what to plan", "TestSendAgain_OnlyWhatIsNotReturned"},
		{"apply", "If that is not possible, that resource is not modified", "TestSendAgain_NoReference"},
		{"apply", "If that is not possible, that resource is not modified", "TestSendAgain_Adopted"},
		{"apply", "If that is not possible, that resource is not modified", "TestSendAgain_AfterACrash"},
		{"apply", "A value that the provider made itself is nobody's to send: the resource is modified, and not_known and note name it", "TestSendAgain_ProviderMadeIt"},
		{"apply", "A value goes to the provider and nowhere else", "TestSendAgain_ValueGoesOnlyToTheProvider"},
		{"apply", "If one is not declared, not set or empty, nothing is applied and the refusal names the secret", "TestMCPApply_MissingSecretAppliesNothing"},
		{"apply", "If one is not declared, not set or empty, nothing is applied", "TestApplySecrets_Read"},
		{"apply", "A value goes to the provider and nowhere else: this answer, the ledger and the apply record have its name and a fingerprint, also where the provider's own error or result repeats it, as it is or quoted, URL-encoded or in base64", "TestSecrets_ValueGoesOnlyToTheProvider"},
		{"plan", "A plan changes the named stack only", "TestMCPApproval_ChangeOutsideTheStackIsRefused"},
		{"plan", "a destroy or override naming another stack's address is refused, whether or not that stack is served", "TestMCPPlan_DestroyInAnotherStackIsRefused"},
		{"plan", "a destroy or override naming another stack's address is refused", "TestMCPPlan_OverrideThatCannotApplyIsRefused"},
		{"stacks", "only to refuse a destroy that would orphan something there", "TestMCPPlan_KnownDependentsExceptionOnlyRefusesAnOrphaningDestroy"},
		{"why", "if the pinned stack is served and that is its own ledger, and otherwise reports the plan unapproved without opening it", "TestMCPWhy_ReportsAForeignPinRatherThanOpeningIt"},
		{"why", "if the pinned stack is served and that is its own ledger", "TestMCP_PinReadsAStackOnlyFromItsOwnLedger"},
		{"--serve", "or else the working directory, if it holds .ubx/", "TestMCPStartup_UbxRootWithoutServeServesThatStack"},
		{"--serve", "or else the working directory, if it holds .ubx/", "TestMCPStartup_NoWalkUpwardFromASubdirectory"},
		{"--serve", "Every tool sees only the served stacks", "TestMCP_UnservedStackIsRefusedByEveryTool"},
		{"--serve", "none takes a path", "TestMCP_LedgerDirIsNeverHonoured"},
		{"--serve", "a $cross or cross-stack pin outside them is refused", "TestMCPPlan_CrossToAnUnservedStackIsRefused"},
		{"--serve", "a $cross or cross-stack pin outside them is refused", "TestMCPApproval_PlanWithAForeignPinIsRefused"},
		{"--serve", "the server does not start if two names are for one", "TestMCPStartup_TwoRootsWithOneLedgerAreRefused"},
		{"--serve", "refuses a call if another stack's ledger is there later", "TestMCP_EveryToolRefusesAnotherStacksLedger"},
		{"--serve", "a destroy's known_dependents check", "TestMCPPlan_KnownDependentsExceptionOnlyRefusesAnOrphaningDestroy"},
	}

	session := connectMCPTestClient(t)
	res, err := session.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	desc := map[string]string{}
	for _, tool := range res.Tools {
		desc[tool.Name] = tool.Description
	}
	desc["--serve"] = newMCPCmd().Flags().Lookup(serveFlagName).Usage
	tests := map[string]bool{}
	files, _ := filepath.Glob("*_test.go")
	executorFiles, _ := filepath.Glob("../core/executor/*_test.go")
	files = append(files, executorFiles...)
	coreFiles, _ := filepath.Glob("../core/*_test.go")
	files = append(files, coreFiles...)
	resolverFiles, _ := filepath.Glob("../core/resolver/*_test.go")
	files = append(files, resolverFiles...)
	decl := regexp.MustCompile(`(?m)^func (Test\w+)\(t \*testing\.T\)`)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range decl.FindAllStringSubmatch(string(b), -1) {
			tests[m[1]] = true
		}
	}
	for _, c := range claims {
		d, ok := desc[c.tool]
		if !ok {
			t.Errorf("%s is not listed; remove its rows with the tool", c.tool)
			continue
		}
		if !strings.Contains(d, c.phrase) {
			t.Errorf("%s's description no longer says %q; update this table with the description", c.tool, c.phrase)
		}
		if !tests[c.test] {
			t.Errorf("%s claims %q, and %s, the test named for it, does not exist", c.tool, c.phrase, c.test)
		}
	}
}

// snapshot lists every regular file under root with its contents, so a
// test can say exactly what a call wrote, changed or removed.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		out[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// changed names every path added, removed or rewritten between two
// snapshots, sorted.
func changed(before, after map[string]string) []string {
	var paths []string
	for p, b := range before {
		if a, ok := after[p]; !ok || a != b {
			paths = append(paths, p)
		}
	}
	for p := range after {
		if _, ok := before[p]; !ok {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	return paths
}

// TestMCPPlan_WritesOnlyPlanFiles: plan writes its own plan file and
// deletes this stack's stale ones, touches nothing else in the stack, adds
// nothing to the ledger, and says so in next.
func TestMCPPlan_WritesOnlyPlanFiles(t *testing.T) {
	h := newChangeHarness(t)
	ledger := core.Open(h.root)
	head, err := ledger.Head()
	if err != nil {
		t.Fatal(err)
	}

	// A plan the ledger has moved past: made on an older head.
	stale := strings.Repeat("c", 64)
	writeFile(t, planFilePath(h.root, stale), `{"stack": "payments", "parent": "`+strings.Repeat("0", 64)+`"}`)

	before := snapshot(t, h.root)
	// Every plan of this stack the ledger has moved past is due to go,
	// the fixture's own included, and nothing else.
	var stalePaths []string
	for path := range before {
		hash, ok := strings.CutSuffix(strings.TrimPrefix(path, filepath.Join(".ubx", "plans")+string(filepath.Separator)), ".json")
		if !ok || !strings.HasPrefix(path, filepath.Join(".ubx", "plans")) {
			continue
		}
		if draft, err := readPlanFile(inDir(h.root), hash); err == nil && draft.Stack == "payments" && draft.Parent != head {
			stalePaths = append(stalePaths, path)
		}
	}
	p := h.plan(t, createWidgetB)
	after := snapshot(t, h.root)

	own := filepath.Join(".ubx", "plans", p.ProposalHash+".json")
	want := append([]string{own}, stalePaths...)
	sort.Strings(want)
	if got := changed(before, after); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("plan changed %v, want exactly its own plan file written and the stale ones removed: %v", got, want)
	}
	if _, ok := after[own]; !ok {
		t.Fatalf("plan file %s was not written", own)
	}
	for _, path := range stalePaths {
		if _, ok := after[path]; ok {
			t.Fatalf("stale plan %s is still there", path)
		}
	}
	if now, _ := ledger.Head(); now != head {
		t.Fatalf("plan moved the ledger head from %s to %s", head, now)
	}
	if _, err := ledger.Read(p.ProposalHash); err == nil {
		t.Fatal("plan put its proposal in the ledger")
	}
	for _, want := range []string{"A copy was saved as a file in the stack's .ubx/plans/", fmt.Sprintf("%d older plan file(s)", len(stalePaths)), "deleted",
		"No infrastructure has been changed and nothing has been approved", p.ApprovalURL} {
		if !strings.Contains(p.Next, want) {
			t.Errorf("next does not say %q:\n%s", want, p.Next)
		}
	}

	// With nothing stale, next does not invent a deletion.
	second := h.plan(t, map[string]any{
		"intent":    map[string]any{"summary": "add widget c"},
		"resources": []any{map[string]any{"type": "fake_widget", "name": "c", "op": "create", "config": map[string]any{"name": "widget-c"}}},
	})
	if strings.Contains(second.Next, "deleted") {
		t.Errorf("next reports a deletion when there was none:\n%s", second.Next)
	}
}

// brokenProviderStack serves a stack whose only provider is not where it should be,
// so any call that tried to reach a provider would fail.
func brokenProviderStack(t *testing.T, root, stack string) *changeHarness {
	t.Helper()
	withSettings(t, root, stack)
	runInstead(t, filepath.Join(t.TempDir(), "no-such-provider"))
	return newChangeHarnessFor(t, root, "")
}

func TestMCPState_NeverContactsAProvider(t *testing.T) {
	root, addr := servedFixtureStack(t)
	h := brokenProviderStack(t, root, "payments")
	var out stateJSON
	callToolJSON(t, h.session, "state", map[string]any{"stack": "payments", "address": addr}, &out)
	if out.Address != addr || len(out.State) == 0 {
		t.Fatalf("state without a reachable provider: %+v", out)
	}
	// The same server's schema does need the provider, which is what
	// makes the state call above evidence rather than luck.
	if msg := callToolError(t, h.session, "schema", map[string]any{"stack": "payments"}); msg == "" {
		t.Fatal("schema succeeded with no provider")
	}
}

// TestMCPState_RecordedProvider: the provider is the ledger's, and not the
// settings', which have another version here. Without address there is none.
func TestMCPState_RecordedProvider(t *testing.T) {
	root := t.TempDir()
	l := core.Open(root)
	recordSettings(t, l, "payments", with(terraform("fake/widget", "0.3.0")))
	created := core.Address{Stack: "payments", Type: "fake_widget", Name: "created"}
	adopted := core.Address{Stack: "payments", Type: "fake_widget", Name: "adopted"}
	shipFakeWidgetCreate(t, l, created, "w-1")
	adoptForTestCLI(t, l, adopted, json.RawMessage(`{"id":"w-2","name":"b"}`))
	h := newChangeHarnessFor(t, root, "")
	recorded := func(args map[string]any, want *core.ProviderRef) {
		t.Helper()
		args["stack"] = "payments"
		var out stateJSON
		callToolJSON(t, h.session, "state", args, &out)
		if !reflect.DeepEqual(out.Provider, want) {
			t.Errorf("%v: %+v, want %+v", args, out.Provider, want)
		}
	}
	recorded(map[string]any{}, nil)
	recorded(map[string]any{"address": created.String()}, &core.ProviderRef{Source: "fake/widget", Version: "0.1.0"})
	recorded(map[string]any{"address": adopted.String()}, nil)

	for _, addr := range []core.Address{created, adopted} {
		head, err := l.Head()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := acceptAfter(t, l, &core.Proposal{
			SchemaVersion: core.SchemaVersion, Stack: "payments", Parent: head, Kind: core.KindChange,
			Intent: core.Intent{Summary: "with a newer provider"},
			Delta: core.Delta{Modifies: []core.Modification{{
				Target: addr, Provider: &core.ProviderRef{Source: "fake/widget", Version: "0.2.0"},
				Before: map[string]json.RawMessage{"name": json.RawMessage(`"a"`)}, After: map[string]json.RawMessage{"name": json.RawMessage(`"c"`)},
			}}},
			Resolution:  core.Resolution{ResolvedAt: "2026-12-28T10:00:00Z", Inputs: []core.ResolutionInput{{Kind: "live_state", Resource: addr.String(), ObservedHash: "deadbeef"}}},
			CostDelta:   core.CostDelta{MonthlyUSD: json.RawMessage(`0`)},
			BlastRadius: core.BlastRadius{Modifies: 1}, Status: core.StatusDraft,
		}); err != nil {
			t.Fatal(err)
		}
		recorded(map[string]any{"address": addr.String()}, &core.ProviderRef{Source: "fake/widget", Version: "0.2.0"})
	}
}

func TestMCPWhy_NeverContactsAProvider(t *testing.T) {
	dir := t.TempDir()
	id := writeHandWrittenEntry(t, dir, restoreProvEntry, "2026-09-14T10:06:00Z", "a")
	h := brokenProviderStack(t, dir, "payments")
	w := h.why(t, map[string]any{"stack": "payments", "subject": id})
	if w.Verdict != verdictNotReverifiable || len(w.Records) != 1 || len(w.Records[0].Changes) == 0 {
		t.Fatalf("why without a reachable provider: %+v", w)
	}
}

// TestMCPWhy_WritesNothing: why across every kind of subject leaves the
// stack root byte-for-byte as it found it.
func TestMCPWhy_WritesNothing(t *testing.T) {
	h := newChangeHarness(t)
	pending := h.plan(t, createWidgetB)
	approved := h.plan(t, map[string]any{
		"intent":    map[string]any{"summary": "add widget c"},
		"resources": []any{map[string]any{"type": "fake_widget", "name": "c", "op": "create", "config": map[string]any{"name": "widget-c"}}},
	})
	h.approve(t, approved.ApprovalURL)

	before := snapshot(t, h.root)
	for _, args := range []map[string]any{
		{"subject": pending.ProposalHash},
		{"subject": approved.ProposalHash[:10]},
		{"subject": h.addr},
		{"subject": h.addr, "attribute": "name"},
	} {
		h.why(t, args)
	}
	if got := changed(before, snapshot(t, h.root)); len(got) != 0 {
		t.Fatalf("why changed files in the stack root: %v", got)
	}
}

// TestMCP_ServedToolsAgreeWhetherAnythingIsServed: `ubx mcp` never starts
// with nothing served (TestMCPStartup_*), so no client can reach this
// state. A server built with an empty set anyway still has every tool say
// nothing is served, stacks included: there is no mode where stacks lists
// nothing while the others refuse.
func TestMCP_ServedToolsAgreeWhetherAnythingIsServed(t *testing.T) {
	calls := map[string]map[string]any{
		"stacks":  {},
		"state":   {"stack": "payments"},
		"schema":  {"stack": "payments"},
		"why":     {"stack": "payments", "subject": "payments.fake_widget.a"},
		"history": {"stack": "payments"},
		"scan":    {"stack": "payments"},
		"plan":    planArgs("payments", map[string]any{}),
		"apply":   {"stack": "payments", "proposal_hash": strings.Repeat("a", 64)},
	}

	unserved := connectMCPTestClient(t)
	for tool, args := range calls {
		if msg := callToolError(t, unserved, tool, args); !strings.Contains(msg, "serves no stacks") || !strings.Contains(msg, "--serve") {
			t.Errorf("%s on a server with nothing served: %s", tool, msg)
		}
	}

	// And served: stacks lists the stack, and none of the others says
	// nothing is served.
	h := newChangeHarness(t)
	var listed stacksJSON
	callToolJSON(t, h.session, "stacks", map[string]any{}, &listed)
	if len(listed.Stacks) != 1 || listed.Stacks[0].Name != "payments" {
		t.Fatalf("stacks on a served server: %+v", listed)
	}
	for tool, args := range calls {
		res := callTool(t, h.session, tool, args)
		if text := toolTextContent(t, res); strings.Contains(text, "serves no stacks") {
			t.Errorf("%s on a served server says nothing is served: %s", tool, text)
		}
	}
}

const billingEntry = `{
  "schema_version": 1, "id": "ID", "stack": "billing", "parent": "PARENT", "kind": "change",
  "intent": {"summary": "a billing widget in the same ledger"},
  "delta": {"creates": [{"stack": "billing", "type": "fake_widget", "name": "invoice", "config": {"name": "invoice"}}]},
  "resolution": {"resolved_at": "2026-08-01T09:00:00Z"},
  "cost_delta": {"monthly_usd": 0},
  "blast_radius": {"creates": 1, "modifies": 0, "destroys": 0},
  "acceptance": {"method": "local", "approvers": ["roozbeh"], "accepted_at": "2026-08-01T09:05:00Z"},
  "status": "accepted"
}`

// UBI-328, ADR 0010's 2026-12-20 amendment: an agent never names an
// executable. No tool takes a provider_path, source, provider_version or
// provider_config; the fields are in none of the input schemas, so a call
// that sends one is rejected by the schema before any handler runs. scan is
// called with each of them, since the scan tool before it did take them.
// provider_path here names a script that would leave a marker if anything
// ever ran it, and the stack is left exactly as it was: not even the salt
// is written.
func TestMCP_ProviderIsNeverNamedByTheCall(t *testing.T) {
	root := withFakeProvider(t, ubxRoot(t))
	marker := filepath.Join(t.TempDir(), "launched")
	script := filepath.Join(t.TempDir(), "agent-provider")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	session := connectMCPTestClientServing(t, root)
	before := snapshot(t, root)

	fields := map[string]any{
		"provider_path":    script,
		"source":           "hashicorp/aws",
		"provider_version": "5.0.0",
		"provider_config":  `{"region":"us-east-1"}`,
	}
	forms := []map[string]any{
		{"stack": "payments"},
		{"stack": "payments", "type": "fake_widget", "name": "never-launched", "lookup": `{"name":"never-launched"}`},
	}
	for _, args := range forms {
		for field, value := range fields {
			call := map[string]any{field: value}
			for k, v := range args {
				call[k] = v
			}
			res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "scan", Arguments: call})
			var refusal string
			switch {
			case err != nil:
				refusal = err.Error()
			case res.IsError:
				refusal = toolTextContent(t, res)
			default:
				t.Fatalf("scan with %s succeeded; the schema must reject it: %s", field, toolTextContent(t, res))
			}
			if !strings.Contains(refusal, "unexpected additional properties") || !strings.Contains(refusal, field) {
				t.Errorf("scan with %s: want the schema's rejection naming the field, got %s", field, refusal)
			}
		}
	}

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("the provider_path a call named was run (marker stat: %v)", err)
	}
	if after := snapshot(t, root); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("a rejected call changed the stack: %v", changed(before, after))
	}

	// And no tool's schema offers the fields at all.
	res, err := session.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		b, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(b, &schema); err != nil {
			t.Fatal(err)
		}
		for field := range fields {
			if _, ok := schema.Properties[field]; ok {
				t.Errorf("%s still advertises %s", tool.Name, field)
			}
		}
	}
}

// The provider comes from the stack's settings, also one of ubx's own, as it does
// for schema, plan and apply. This stack has only that; the launch of those is
// pointed at fakeprovider. scan reads through it both what the call describes and what
// the ledger holds.
func TestMCP_ProviderComesFromTheSettings(t *testing.T) {
	withFakeDynamicLaunch(t)
	root, _ := servedFixtureStack(t)
	recordSettings(t, core.Open(root), "payments", with(own("fake")))
	session := connectMCPTestClientServing(t, root)

	if out, text := scanCall(t, session, map[string]any{"type": "fake_widget", "name": "from-config", "lookup": `{"name":"from-config"}`}); out.Summary.Unmanaged != 1 {
		t.Fatalf("scan with only one of ubx's own: %s", text)
	}
	if out, text := scanCall(t, session, nil); out.Summary != (scanServedSummary{Total: 1, Clean: 1}) {
		t.Fatalf("want the one resource read clean through it, got %s", text)
	}
}

// A stack without settings, or whose settings have no provider, is refused, and
// the call cannot make up the difference. The refusal says how the stack gets
// one, and nothing is written, not even the salt.
func TestMCP_StackWithNoProviderIsRefused(t *testing.T) {
	for says, prepare := range map[string]func(root string){
		"its settings come first":               func(root string) {},
		"the stack's settings have no provider": func(root string) { recordSettings(t, core.Open(root), "payments", with()) },
	} {
		root := t.TempDir()
		prepare(root)
		session := connectMCPTestClientServing(t, "payments="+root)
		before := snapshot(t, root)
		for _, args := range []map[string]any{
			{"stack": "payments", "type": "fake_widget", "name": "no-provider", "lookup": `{"name":"no-provider"}`},
		} {
			saysAll(t, "scan", callToolError(t, session, "scan", args), []string{says})
		}
		if got := changed(before, snapshot(t, root)); len(got) != 0 {
			t.Errorf("a refused scan changed the stack: %v", got)
		}
	}
}

// A call that names no stack is refused with the names it could have used.
// Left out altogether, the schema refuses it: stack is required.
func TestMCP_CallWithNoStackNamesTheServedOnes(t *testing.T) {
	root, addr := servedFixtureStack(t)
	h := newChangeHarnessFor(t, root, "")
	noStack := planArgs("", createWidgetB)
	delete(noStack, "stack")
	for tool, args := range map[string]map[string]any{
		"state":   {},
		"schema":  {},
		"why":     {"subject": addr},
		"history": {},
		"scan":    {},
		"plan":    noStack,
		"apply":   {"proposal_hash": nobodysID},
	} {
		res, err := h.session.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
		if err == nil {
			err = errors.New(toolTextContent(t, res))
			if !res.IsError {
				t.Errorf("%s without a stack succeeded: %v", tool, err)
			}
		}
		if !strings.Contains(err.Error(), "stack") {
			t.Errorf("%s without a stack: %v", tool, err)
		}
		args["stack"] = ""
		if msg := callToolError(t, h.session, tool, args); !strings.Contains(msg, "stack is required. Served stacks: payments") {
			t.Errorf("%s with an empty stack: %s", tool, msg)
		}
	}
}
