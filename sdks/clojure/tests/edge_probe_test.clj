;; Edge liveness probe driver (PROTOCOL.md 3a; checklist sdks/testtools/EDGE_PROBE.md).
;; Driven by tests/edge_probe.sh against the wssserver -edge fixture: prints
;; `TUNNEL_URL:`, one `STATE <edgeState>` line per transition and
;; `CLOSED <closeReason>` when the tunnel closes, then exits.
;; Config comes from the environment (clojure -M -e passes no argv):
;;   EDGE_PROBE_WS   ws url of the fixture    EDGE_PROBE_IV   interval in ms
;; run from sdks/clojure: clojure -M -e '(load-file "tests/edge_probe_test.clj")'
(load-file "etunnel.clj")

(let [ws (System/getenv "EDGE_PROBE_WS")
      iv (Long/parseLong (System/getenv "EDGE_PROBE_IV"))
      t (etunnel/connect! ws 3000 :edge-probe-interval iv)]
  (println "TUNNEL_URL:" (:url t))
  (flush)
  (let [deadline (+ (System/currentTimeMillis) 30000)]
    (loop [prev ::init]
      (let [s (etunnel/edge-state t)]
        (when (not= s prev)
          (println "STATE" (name s))
          (flush))
        (cond
          (etunnel/closed? t) (do (println "CLOSED" (etunnel/close-reason t))
                                  (flush)
                                  (System/exit 0))
          (< (System/currentTimeMillis) deadline) (do (Thread/sleep 50) (recur s))
          :else (do (println "TIMEOUT waiting for tunnel close") (System/exit 2))))))
  (System/exit 2))
