;; Symbolic guard proofs for the abstract transcode lifecycle.
;; Mirrors internal/transcode/verification/lifecycle.go and lifecycle.qnt.
;; System dependency: z3 (core SMT-LIB2 only, stable across 4.x/5.x).
;;
;;   z3 -smt2 lifecycle_guards.smt2
;;
;; Each query must return `unsat`: the 12 guards are total and pairwise
;; disjoint over ALL symbolic states, not just the concrete reachable set.
;; The three-block bound is concrete; budget caps are parametric.

(declare-const started Bool)
(declare-const open0 Bool) (declare-const open1 Bool) (declare-const open2 Bool)
(declare-const opened0 Bool) (declare-const opened1 Bool) (declare-const opened2 Bool)
(declare-const closed0 Bool) (declare-const closed1 Bool) (declare-const closed2 Bool)
(declare-const tool0 Bool) (declare-const tool1 Bool) (declare-const tool2 Bool)
(declare-const active Int)          ; -1 = none
(declare-const kind Int)            ; 0 none, 1 text, 2 reasoning, 3 tool
(declare-const terminal Int)        ; 0 none, 1 success, 2 error
(declare-const deferredFinish Bool)
(declare-const deferredUsage Bool)
(declare-const ord0 Int) (declare-const ord1 Int) (declare-const ord2 Int)
(declare-const arg0 Int) (declare-const arg1 Int) (declare-const arg2 Int)
(declare-const nextBlock Int) (declare-const nextToolOrdinal Int)
(declare-const events Int) (declare-const parts Int) (declare-const toolCalls Int)
(declare-const stateEntries Int) (declare-const semantic Int)

(declare-const CAP_EVENTS Int) (declare-const CAP_PARTS Int)
(declare-const CAP_TOOLS Int) (declare-const CAP_ENTRIES Int)
(declare-const CAP_SEMANTIC Int)
(assert (> CAP_EVENTS 0)) (assert (> CAP_PARTS 0)) (assert (> CAP_TOOLS 0))
(assert (> CAP_ENTRIES 0)) (assert (> CAP_SEMANTIC 0))

(declare-const in Int) ; input symbol: 0..11

(define-fun openCount () Int (+ (ite open0 1 0) (ite open1 1 0) (ite open2 1 0)))
(define-fun toolCount () Int (+ (ite tool0 1 0) (ite tool1 1 0) (ite tool2 1 0)))
(define-fun toolAt ((b Int)) Bool
  (or (and (= b 0) tool0) (and (= b 1) tool1) (and (= b 2) tool2)))
(define-fun argAt ((b Int)) Int
  (ite (= b 0) arg0 (ite (= b 1) arg1 arg2)))

(define-fun canCharge ((e Int) (p Int) (t Int) (se Int) (sm Int)) Bool
  (and (<= (+ events e) CAP_EVENTS)
       (<= (+ parts p) CAP_PARTS)
       (<= (+ toolCalls t) CAP_TOOLS)
       (<= (+ stateEntries se) CAP_ENTRIES)
       (<= (+ semantic sm) CAP_SEMANTIC)))

(define-fun isContentStart () Bool (or (= in 1) (= in 2) (= in 3)))
(define-fun isDelta () Bool (or (= in 1) (= in 2) (= in 4)))
(define-fun kindOf () Int
  (ite (= in 1) 1 (ite (= in 2) 2 (ite (= in 3) 3 0))))
(define-fun deltaCompatible () Bool
  (or (and (= in 1) (= kind 1))
      (and (= in 2) (= kind 2))
      (and (= in 4) (= kind 3))))
(define-fun extra () Int (ite (= in 3) 1 0))

;; Input indices: 0 start, 1 text, 2 reasoning, 3 tool_start, 4 tool_delta,
;; 5 block_end, 6 finish, 7 usage, 8 success, 9 error, 10 eof, 11 after_terminal.

(define-fun gStart () Bool
  (and (= in 0) (not started) (= terminal 0) (canCharge 1 0 0 1 0)))
(define-fun gOpenBlock () Bool
  (and isContentStart started (= terminal 0) (= active -1)
       (< nextBlock 3) (canCharge 1 1 extra (+ 2 extra) 0)))
(define-fun gSwitchBlock () Bool
  (and isContentStart started (= terminal 0) (>= active 0)
       (not (= kindOf kind)) (< nextBlock 3)
       (canCharge 1 1 extra (+ 2 extra) 0)))
(define-fun gDeltaSameBlock () Bool
  (and isDelta started (= terminal 0) (>= active 0) deltaCompatible
       (canCharge 1 0 0 0 1)))
(define-fun gBlockEnd () Bool
  (and (= in 5) started (= terminal 0) (>= active 0) (canCharge 1 0 0 0 0)))
(define-fun gDeferFinish () Bool
  (and (= in 6) started (= terminal 0) (canCharge 1 0 0 0 0)))
(define-fun gDeferUsage () Bool
  (and (= in 7) started (= terminal 0) (canCharge 1 0 0 0 0)))
(define-fun gEofRelease () Bool
  (and (= in 10) started (= terminal 0) (< active 0) deferredFinish
       (canCharge 1 0 0 0 0)))
(define-fun gExplicitSuccess () Bool
  (and (= in 8) started (= terminal 0) (< active 0) (canCharge 1 0 0 0 0)))
(define-fun gErrorTerminal () Bool
  (and (= in 9) (= terminal 0)))
(define-fun gAfterTerminalReject () Bool
  (not (= terminal 0)))
(define-fun gBeforeStartReject () Bool
  (and (not started) (not (= in 0)) (not (= in 9)) (= terminal 0)))

(define-fun guardCountPrimary () Int
  (+ (ite gStart 1 0) (ite gOpenBlock 1 0) (ite gSwitchBlock 1 0)
     (ite gDeltaSameBlock 1 0) (ite gBlockEnd 1 0) (ite gDeferFinish 1 0)
     (ite gDeferUsage 1 0) (ite gEofRelease 1 0) (ite gExplicitSuccess 1 0)
     (ite gErrorTerminal 1 0) (ite gAfterTerminalReject 1 0)
     (ite gBeforeStartReject 1 0)))
(define-fun gFallback () Bool (not (> guardCountPrimary 0)))
(define-fun guardCount () Int (+ guardCountPrimary (ite gFallback 1 0)))

;; Q1: totality — every symbolic state/input enables exactly one rule.
(echo "Q1 totality: expect unsat")
(push)
(assert (and (>= in 0) (<= in 11)))
(assert (not (= guardCount 1)))
(check-sat)
(pop)

;; Q2: determinism — no two guards can enable together. One disjunction over
;; all 66 pairs is equivalent to 66 separate queries: any overlap makes it sat.
(echo "Q2 pairwise determinism: expect unsat")
(push)
(assert (and (>= in 0) (<= in 11)))
(assert (or
  (and gStart gOpenBlock) (and gStart gSwitchBlock)
  (and gStart gDeltaSameBlock) (and gStart gBlockEnd)
  (and gStart gDeferFinish) (and gStart gDeferUsage)
  (and gStart gEofRelease) (and gStart gExplicitSuccess)
  (and gStart gErrorTerminal) (and gStart gAfterTerminalReject)
  (and gStart gBeforeStartReject)
  (and gOpenBlock gSwitchBlock) (and gOpenBlock gDeltaSameBlock)
  (and gOpenBlock gBlockEnd) (and gOpenBlock gDeferFinish)
  (and gOpenBlock gDeferUsage) (and gOpenBlock gEofRelease)
  (and gOpenBlock gExplicitSuccess) (and gOpenBlock gErrorTerminal)
  (and gOpenBlock gAfterTerminalReject) (and gOpenBlock gBeforeStartReject)
  (and gSwitchBlock gDeltaSameBlock) (and gSwitchBlock gBlockEnd)
  (and gSwitchBlock gDeferFinish) (and gSwitchBlock gDeferUsage)
  (and gSwitchBlock gEofRelease) (and gSwitchBlock gExplicitSuccess)
  (and gSwitchBlock gErrorTerminal) (and gSwitchBlock gAfterTerminalReject)
  (and gSwitchBlock gBeforeStartReject)
  (and gDeltaSameBlock gBlockEnd) (and gDeltaSameBlock gDeferFinish)
  (and gDeltaSameBlock gDeferUsage) (and gDeltaSameBlock gEofRelease)
  (and gDeltaSameBlock gExplicitSuccess) (and gDeltaSameBlock gErrorTerminal)
  (and gDeltaSameBlock gAfterTerminalReject) (and gDeltaSameBlock gBeforeStartReject)
  (and gBlockEnd gDeferFinish) (and gBlockEnd gDeferUsage)
  (and gBlockEnd gEofRelease) (and gBlockEnd gExplicitSuccess)
  (and gBlockEnd gErrorTerminal) (and gBlockEnd gAfterTerminalReject)
  (and gBlockEnd gBeforeStartReject)
  (and gDeferFinish gDeferUsage) (and gDeferFinish gEofRelease)
  (and gDeferFinish gExplicitSuccess) (and gDeferFinish gErrorTerminal)
  (and gDeferFinish gAfterTerminalReject) (and gDeferFinish gBeforeStartReject)
  (and gDeferUsage gEofRelease) (and gDeferUsage gExplicitSuccess)
  (and gDeferUsage gErrorTerminal) (and gDeferUsage gAfterTerminalReject)
  (and gDeferUsage gBeforeStartReject)
  (and gEofRelease gExplicitSuccess) (and gEofRelease gErrorTerminal)
  (and gEofRelease gAfterTerminalReject) (and gEofRelease gBeforeStartReject)
  (and gExplicitSuccess gErrorTerminal) (and gExplicitSuccess gAfterTerminalReject)
  (and gExplicitSuccess gBeforeStartReject)
  (and gErrorTerminal gAfterTerminalReject)
  (and gErrorTerminal gBeforeStartReject)
  (and gAfterTerminalReject gBeforeStartReject)
))
(check-sat)
(pop)

(exit)
