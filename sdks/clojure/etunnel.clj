;; etunnel SDK for Clojure — dependencies: cheshire (JSON) via deps.edn.
;; Uses the JDK 11+ built-in WebSocket + HttpClient; buffer-based protocol
;; client (bodies buffered per stream; no WS upgrades).
;;
;; Run:   clojure -M -m etunnel 3000
;; Embed: (def t (etunnel/connect! "wss://t.etun.uk/tunnel" 3000))
;;        (:url t)        (etunnel/close! t)
(ns etunnel
  (:require [cheshire.core :as json])
  (:import [java.net URI]
           [java.net.http HttpClient HttpClient$Version HttpRequest
            HttpRequest$BodyPublishers HttpResponse HttpResponse$BodyHandlers WebSocket
            WebSocket$Listener]
           [java.nio ByteBuffer]
           [java.util.concurrent ConcurrentHashMap Executors ScheduledExecutorService
            ThreadFactory TimeUnit]))

;; --- Edge liveness probe (PROTOCOL.md 3a, mirrors sdk/edge.go) ---
;; ping/pong only proves the control socket is alive; the public hostname can
;; stop routing while the socket stays up. The SDK therefore probes its own URL
;; periodically and makes the result observable (:edge-state in the tunnel map,
;; `edge-state`), closing the tunnel only when the edge itself says it no
;; longer knows the hostname (a reconnect re-lands it).

(def ^:const edge-health-path
  "Probe path answered by the edge itself (literal mirror of the server's)."
  "/.well-known/etunnel-health")

(def ^:const edge-header
  "Marks a genuine edge answer (200 or 404); anything without it is unreachable."
  "X-Etunnel-Edge")

(def ^:const default-edge-probe-interval-ms
  "connect! with :edge-probe-interval nil/0 probes this often (ms)."
  60000)

(def ^:const edge-probe-timeout-ms
  "Bounds one probe request (ms)."
  10000)

;; Caps the wait before the very first probe so a short interval in tests is
;; not stretched by the production delay.
(def ^:private edge-probe-first-delay-ms 3000)
;; Consecutive "tunnel unknown" answers from the edge that close the tunnel.
(def ^:private edge-lost-threshold 2)
;; Bounds how often a persistently unreachable edge is reported after the first
;; transition line.
(def ^:private edge-probe-fail-log-every-ms 300000)

;; The probe deliberately uses the host's default network path (default proxy
;; selector, environment proxies honoured): it must see what a local browser
;; would see, not the local-service client, which bypasses proxies.
(def ^:private edge-http
  (.. (HttpClient/newBuilder)
      (connectTimeout (java.time.Duration/ofMillis edge-probe-timeout-ms))
      build))

(defn- logf
  "One lifecycle line on stderr, in the SDK's usual `etunnel: ...` style."
  [fmt & args]
  (binding [*out* *err*]
    (println (str "etunnel: " (apply format fmt args)))))

(def ^:const maxp 32768)
(def ^:private hop
  #{"connection" "transfer-encoding" "keep-alive" "upgrade" "proxy-connection"
    "te" "trailer" "content-length" "host"})

(def ^:private err-page-a
  "<!doctype html><html><head><meta charset=\"utf-8\">
<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">
<title>502 - local app down</title>
<style>
:root{--bg:#0b0e14;--panel:#0d1117;--line:#21262d;--fg:#e6edf3;--dim:#8b949e;--green:#3fb950}
*{box-sizing:border-box;margin:0;padding:0}
body{font-family:ui-monospace,'SF Mono',Menlo,Consolas,monospace;background:var(--bg);color:var(--fg);
display:flex;min-height:100vh;align-items:center;justify-content:center;line-height:1.6}
main{max-width:600px;padding:2.5rem 1.5rem;width:100%}
.badge{display:inline-block;border:1px solid rgba(248,81,73,.4);color:#f85149;border-radius:99px;
padding:.2rem .8rem;font-size:.72rem;letter-spacing:.08em;text-transform:uppercase;margin-bottom:1.1rem}
h1{font-size:1.6rem;letter-spacing:-.01em;margin-bottom:.4rem}
h1 .g{color:var(--green)}
p{color:var(--dim);font-size:.9rem;margin-bottom:1.4rem}
.panel{background:var(--panel);border:1px solid var(--line);border-radius:12px;padding:1.1rem 1.3rem;margin-bottom:1.1rem}
.panel .k{color:var(--dim);font-size:.72rem;text-transform:uppercase;letter-spacing:.08em;margin-bottom:.3rem}
.panel .v{font-size:.9rem;word-break:break-all}
.err{color:#f85149}
.tip{border-left:3px solid var(--green);padding:.8rem 1rem;margin-top:1.2rem;font-size:.82rem;color:var(--dim)}
.tip b{color:var(--fg)}
footer{margin-top:2rem;font-size:.75rem;color:var(--dim)}
footer a{color:#58a6ff;text-decoration:none}
.pulse{display:inline-block;width:.55em;height:.55em;border-radius:50%;background:var(--green);
margin-right:.5em;animation:p 1.2s ease-in-out infinite}
@keyframes p{0%,100%{opacity:1}50%{opacity:.25}}
@media(prefers-reduced-motion:reduce){.pulse{animation:none}}
</style></head><body><main>
<span class=\"badge\">502 local app down</span>
<h1>tunnel up, <span class=\"g\">local app</span> is not</h1>
<p>The tunnel connection is alive, but nothing answered when we knocked.</p>
<div class=\"panel\">
<div class=\"k\">error</div><div class=\"v err\">")

(def ^:private err-page-b
  "</div>
</div>
<div class=\"tip\"><span class=\"pulse\"></span><b>Fix:</b> start your local service and reload -
the tunnel stays connected and keeps retrying for you.</div>
<footer>powered by <a href=\"https://etun.uk\">etunnel</a></footer>
</main></body></html>")

(defn- local-error-page
  "Themed 502 page shown when the local app is down (same HTML as the other SDKs)."
  [msg]
  (str err-page-a
       (clojure.string/escape (str msg) {\& "&amp;" \< "&lt;" \> "&gt;"})
       err-page-b))

(defn- frame
  "kind 0x01 data / 0x02 fin / 0x03 rst"
  [kind sid ^bytes payload]
  (let [b (byte-array (+ 9 (alength payload)))]
    (aset-byte b 0 kind)
    (doseq [[idx val] {1 24, 2 16, 3 8}]
      (aset-byte b idx (unchecked-byte (bit-and (bit-shift-right sid val) 0xFF))))
    (aset-byte b 4 (unchecked-byte (bit-and sid 0xFF)))
    (let [n (alength payload)]
      (doseq [[idx val] {5 24, 6 16, 7 8}]
        (aset-byte b idx (unchecked-byte (bit-and (bit-shift-right n val) 0xFF))))
      (aset-byte b 8 (unchecked-byte (bit-and n 0xFF)))
      (System/arraycopy payload 0 b 9 n))
    b))

(defn- send-frame! [^WebSocket ws kind sid payload]
  (.join (.sendBinary ws (ByteBuffer/wrap (frame kind sid payload)) true)))

(defn- send-text! [^WebSocket ws ^String s]
  (.join (.sendText ws s true)))

(defn- parse-frame
  "returns [kind sid payload-bytes]"
  [^bytes b]
  (when (>= (alength b) 9)
    (let [u (fn [i] (bit-and (aget b i) 0xFF))
          sid (bit-or (bit-shift-left (u 1) 24) (bit-shift-left (u 2) 16)
                      (bit-shift-left (u 3) 8) (u 4))
          n   (bit-or (bit-shift-left (u 5) 24) (bit-shift-left (u 6) 16)
                      (bit-shift-left (u 7) 8) (u 8))
          payload (java.util.Arrays/copyOfRange b 9 (min (+ 9 n) (alength b)))]
      [(u 0) sid payload])))

(defn- local-request
  "Executes one request against the local service. Returns [status headers body-bytes]."
  [^HttpClient http local method path ^bytes body]
  (try
    (let [builder (-> (HttpRequest/newBuilder)
                      (.uri (URI/create (str "http://" local path)))
                      (.timeout (java.time.Duration/ofSeconds 120)))
          _ (.method builder method
                     (HttpRequest$BodyPublishers/ofByteArray body))
          resp (.send ^HttpClient http (.build builder) (HttpResponse$BodyHandlers/ofByteArray))
          hdrs (->> (.map (.headers resp))
                    .entrySet
                    (mapcat (fn [^java.util.Map$Entry e]
                              (map (fn [v] [(str (.getKey e)) (str v)])
                                   (.getValue e))))
                    (remove (fn [[k _]] (contains? hop (clojure.string/lower-case k))))
                    (group-by first)
                    (map (fn [[k kvs]] [k (mapv second kvs)]))
                    (into {}))]
      [(.statusCode resp) hdrs (.body resp)])
    (catch Exception e
      [502 {"Content-Type" ["text/html; charset=utf-8"]}
       (.getBytes (local-error-page (.getMessage e)))])))

(defn- normalize-routes
  "Validate + compile a route table ({:keys [prefix addr strip]}): trims
   trailing slashes (\"/\" stays), rejects duplicates and malformed prefixes,
   sorts longest-first."
  [routes]
  (let [[out seen]
        (reduce (fn [[acc seen] [i r]]
                  (let [p (str (:prefix r ""))]
                    (cond
                      (empty? (:prefix r))
                      (throw (ex-info (str "etunnel: route[" i "]: prefix is required (use \"/\" for the fallback route)") {}))
                      (empty? (str (:addr r "")))
                      (throw (ex-info (str "etunnel: route[" i "]: addr is required") {}))
                      (not (.startsWith ^String p "/"))
                      (throw (ex-info (str "etunnel: route[" i "]: prefix \"" p "\" must start with '/'") {}))
                      :else
                      (let [t (if (> (count p) 1) (clojure.string/replace p #"/+$" "") p)]
                        (when (contains? seen t)
                          (throw (ex-info (str "etunnel: route[" i "]: duplicate prefix \"" t "\"") {})))
                        [(conj acc {:prefix t :addr (:addr r) :strip (boolean (:strip r))})
                         (conj seen t)]))))
                [[] #{}]
                (map-indexed vector routes))]
    (vec (sort-by (comp count :prefix) > out))))

(defn- route-for
  "Resolve \"path?query\" against the normalized table: {:addr .. :path ..} or nil."
  [routes path-and-query]
  (let [qi (.indexOf ^String path-and-query (int \?))
        [path query] (if (neg? qi)
                       [path-and-query ""]
                       [(subs path-and-query 0 qi) (subs path-and-query qi)])]
    (some (fn [r]
            (let [p (:prefix r)]
              (when (or (= p "/") (= path p) (.startsWith ^String path (str p "/")))
                {:addr (:addr r)
                 :path (str (if (and (:strip r) (not= p "/"))
                              (if (= path p) "/" (subs path (count p)))
                              path)
                            query)})))
          routes)))

;; SDK version reported in hello.version; stamped by scripts/bump-release.py.
(def version "1.7.56")

(defn- edge-probe-once!
  "One GET classified per PROTOCOL.md 3a. Returns {:state :ok|:unreachable|:unknown
   :lost bool :err string}; :lost is true only for a marked 404 - every other
   failure is unreachable."
  [^WebSocket ws url hostname base]
  (let [target (str (if (clojure.string/blank? base) url base) edge-health-path)
        unreachable (fn [err] {:state :unreachable :lost false :err err})]
    (try
      (let [builder (-> (HttpRequest/newBuilder)
                        (.uri (URI/create target))
                        (.timeout (java.time.Duration/ofMillis edge-probe-timeout-ms))
                        (.header "Accept" "application/json")
                        (.header "Cache-Control", "no-store")
                        (.header "User-Agent" (str "etunnel-edge-probe/" version))
                        .GET)
            resp (.send ^HttpClient edge-http (.build builder) (HttpResponse$BodyHandlers/ofByteArray))
            code (.statusCode ^HttpResponse resp)]
        ;; When `base` overrides the URL the Go SDK still sends
        ;; Host: <welcome.hostname> (the edge routes and vouches by Host).
        ;; java.net.http refuses a restricted Host header on the builder, so
        ;; the override is probed under its own host.
        (if-not (.isPresent (.firstValue (.headers resp) edge-header))
          (unreachable (format "etunnel: edge probe: %s answered %d without %s (not an etunnel edge)"
                               hostname code edge-header))
          (case code
            200 {:state :ok :lost false :err nil}
            404 {:state :unknown :lost true
                 :err (format "etunnel: edge probe: %s: edge reports no tunnel for this hostname" hostname)}
            (unreachable (format "etunnel: edge probe: %s: unexpected status %d" hostname code)))))
      (catch Exception e
        (unreachable (str "etunnel: edge probe: " (or (.getMessage e) (str e))))))))

(defn- edge-probe-step!
  "One scheduled run: classify, record state transitions (logged once each, then
   at most every 5 min while unreachable), and close when the edge has forgotten
   the tunnel edge-lost-threshold probes in a row. Returns true when it closed."
  [t close-with! lost last-fail-log]
  (let [r (edge-probe-once! ^WebSocket (:ws t) (:url t) (:hostname t) (:edge-probe-base t))
        state (:state r)
        edge-state (:edge-state t)]
    (reset! lost (if (:lost r) (inc @lost) 0))
    (if (= state @edge-state)
      (when (and (= state :unreachable)
                 (>= (- (System/currentTimeMillis) @last-fail-log) edge-probe-fail-log-every-ms))
        (logf "edge still unreachable: %s" (:err r))
        (reset! last-fail-log (System/currentTimeMillis)))
      (do
        (reset! edge-state state)
        (case state
          :ok          (logf "edge reachable: %s routes to this tunnel" (:hostname t))
        :unreachable (do (logf "edge unreachable: %s (the public URL may not work from this host; tunnel kept)" (:err r))
                         (reset! last-fail-log (System/currentTimeMillis)))
        nil)))
    (when (>= @lost edge-lost-threshold)
      (logf "edge does not know this tunnel (%d consecutive probes): closing so a reconnect re-lands it" @lost)
      (close-with! "edge lost tunnel")
      true)))

(defn- start-edge-probe!
  "Schedules the edge probe loop for tunnel map `t` on a daemon timer. Returns
   the ScheduledExecutorService, or nil when probing is disabled (negative
   interval-ms). The loop stops with the tunnel: close-with! shuts the executor
   down, and a dead socket is noticed on the next tick."
  [t close-with! interval-ms]
  (when-not (neg? interval-ms)
    (let [^WebSocket ws (:ws t)
          closed (:closed t)
          exec ^ScheduledExecutorService
          (Executors/newSingleThreadScheduledExecutor
            (reify ThreadFactory
              (newThread [_ r]
                (doto (Thread. ^Runnable r "etunnel-edge-probe") (.setDaemon true)))))
          lost (atom 0)
          last-fail-log (atom 0)
          every (max 1 interval-ms)
          task (fn []
                 (try
                   ;; Stop with the tunnel (no leaked timer): a dead socket needs no probe.
                   (if (or @closed (.isInputClosed ws) (.isOutputClosed ws))
                     (.shutdownNow exec)
                     (when (edge-probe-step! t close-with! lost last-fail-log)
                       (.shutdownNow exec)))
                   (catch Throwable e
                     ;; scheduleWithFixedDelay silently cancels a task that throws; keep looping.
                     (binding [*out* *err*] (println "etunnel: edge probe:" (.getMessage e))))))]
      ;; First probe after min(interval, 3s) - a short interval is not
      ;; stretched by the production delay.
      (.scheduleWithFixedDelay exec task (min every edge-probe-first-delay-ms) every TimeUnit/MILLISECONDS)
      exec)))

(defn edge-state
  "Result of the most recent edge probe for tunnel map t (PROTOCOL.md 3a):
   :unknown (no probe completed / probing disabled), :ok, or :unreachable.
   Also readable as @(:edge-state t)."
  [t]
  (some-> t :edge-state deref))

(defn close-reason
  "Reason carried by the bye that closed the tunnel (\"\" while open)."
  [t]
  (some-> t :close-reason deref))

(defn closed?
  "True once close! ran (with any reason) or the socket is gone."
  [t]
  (boolean
   (or (some-> t :closed deref)
       (let [^WebSocket ws (:ws t)]
         (or (.isInputClosed ws) (.isOutputClosed ws))))))

(defn- env-edge-probe-interval
  "ETUNNEL_EDGE_PROBE_INTERVAL_MS (CLI): nil/0 = 60s default, negative disables."
  []
  (when-let [s (not-empty (some-> (System/getenv "ETUNNEL_EDGE_PROBE_INTERVAL_MS") .trim))]
    (try (Long/parseLong s) (catch Exception _ nil))))

(defn- handle-text
  [ws ctx m]
  (case (:type m)
    "welcome" (if (and (:proto m) (> (:proto m) 1))
                ;; #338: PROTOCOL.md section 3 both-sides version gate -
                ;; reject newer protocols loudly; missing proto = v1.
                (reset! (:state ctx)
                        {:proto-error (str "etunnel: proto_version: server speaks protocol v" (:proto m) "; update the SDK")
                         :ws ws})
                (reset! (:state ctx)
                {:url (:url m) :ws ws :hostname (or (:hostname m) "")
                 ;; server-signed token: reclaim the same subdomain on reconnect
                 :resume-token (or (:resumeToken m) "")
                 :close! (fn []
                           (send-text! ws (json/generate-string
                                            {:type "bye" :reason "client closed"}))
                           (.join (.sendClose ws WebSocket/NORMAL_CLOSURE "bye")))}))
    "error" (reset! (:state ctx)
              {:error (str "etunnel: " (or (:code m) "?") ": " (or (:message m) ""))
               :code (:code m)})
    "req" (.put ^ConcurrentHashMap (:streams ctx)
              (long (:streamId m))
              {:req m :body (java.io.ByteArrayOutputStream.)}),
    "ping" (locking (:out-lock ctx)
             (send-text! ws (json/generate-string {:type "pong" :ts (or (:ts m) 0)})))
    "bye" (when-let [f (:close! @(:state ctx))] (f))
    nil))

(defn- serve-stream
  [ctx sid st]
  (try
    (let [req (:req st)
          body (.toByteArray ^java.io.ByteArrayOutputStream (:body st))
          routes (:routes ctx)
          hit (when routes (route-for routes (:path req "/")))
          [status hdrs out] (if (and routes (nil? hit))
                              [404 {"Content-Type" ["text/plain; charset=utf-8"]}
                               (.getBytes "404 page not found (no route matches this path)\n")]
                              (local-request (:http ctx)
                                (if (and routes hit) (:addr hit) (:local ctx))
                                (:method req "GET")
                                (if (and routes hit) (:path hit) (:path req "/"))
                                body))
          ws ^WebSocket (:ws @(:state ctx))]
      (locking (:out-lock ctx)
        (send-text! ws (json/generate-string {:type "res" :streamId sid
                                              :status status :headers hdrs}))
        (loop [i 0]
          (when (< i (alength ^bytes out))
            (send-frame! ws 0x01 sid
                         (java.util.Arrays/copyOfRange ^bytes out i
                           (min (+ i maxp) (alength ^bytes out))))
            (recur (+ i maxp))))
        (send-frame! ws 0x02 sid (byte-array 0))))
    (catch Exception e
      (binding [*out* *err*]
        (println "serve-error:" (.getMessage e))))))

(defn- handle-binary
  [ctx ^bytes b]
  (when-let [[kind sid payload] (parse-frame b)]
    
    (when-let [st (.get ^ConcurrentHashMap (:streams ctx) sid)]
      (case kind
        1 (.write ^java.io.ByteArrayOutputStream (:body st) payload)
        2 (do (.remove ^ConcurrentHashMap (:streams ctx) sid)
              (future (serve-stream ctx sid st)))
        3 (.remove ^ConcurrentHashMap (:streams ctx) sid)
        nil))))

(defn connect!
  "Connects to the etunnel server exposing the local service at local
  (\"127.0.0.1:3000\" or a port number). Blocks until the server's welcome
  (15s timeout) and returns the state map with :url, :hostname, :ws,
  :resume-token and :close! - a plain map, so (:url t) / (close! t), no deref.
  Edge probe (PROTOCOL.md 3a): :edge-probe-interval (ms; nil/0 = 60s default,
  negative disables) and :edge-probe-url (override base URL; probed under its
  own host - java.net.http forbids setting Host). The result is exposed via
  (edge-state t) / (:edge-state t) - an atom holding :unknown|:ok|:unreachable -
  and (close-reason t); two consecutive 'edge does not know this tunnel'
  answers close the tunnel with reason \"edge lost tunnel\"."
  [server local & {:keys [token subdomain resume policy routes edge-probe-interval edge-probe-url]}]
  (let [policy (when policy (if (string? policy) (json/parse-string policy) policy))
        _ (when (and policy (not (map? policy)))
            (throw (ex-info "etunnel: policy must be a JSON object" {})))
        routes (when routes (normalize-routes routes))
        _ (when (and routes (empty? routes))
            (throw (ex-info "etunnel: routes must not be empty" {})))
        local (when local
                (let [s (str local)]
                  (if (re-matches #"\d+" s) (str "127.0.0.1:" s) s)))
        state (atom nil)
        streams (ConcurrentHashMap.)
        out-lock (Object.)
        http (.. (HttpClient/newBuilder)
                 (version HttpClient$Version/HTTP_1_1)
                 (proxy (java.net.ProxySelector/of nil))
                 (connectTimeout (java.time.Duration/ofSeconds 10))
                 build)
        listener (proxy [WebSocket$Listener] []
                   (onOpen [ws] (.request ws 1) nil)
                   (onText [ws data _]
                     (handle-text ws {:state state :streams streams :out-lock out-lock}
                                  (json/parse-string (str data) true))
                     (.request ws 1)
                     nil)
                   (onBinary [ws data _]
                     (let [b (byte-array (.remaining data))]
                       (.get data b)
                       (handle-binary {:state state :streams streams
                                       :out-lock out-lock :http http :local local
                                       :routes routes} b)
                       (.request ws 1)
                       nil))
                   (onPing [ws msg]
                     (.join (.sendPong ws msg))
                     (.request ws 1)
                     nil))
        ws (.. (HttpClient/newHttpClient)
               newWebSocketBuilder
               (subprotocols "etunnel-v1" (into-array String []))
               (buildAsync (URI/create server) listener)
               join)
        _ (send-text! ws (json/generate-string
                           (cond-> {:type "hello" :proto 1
                                    :client (str "etunnel-clojure/" version)
                                    :version version}
                             subdomain (assoc :subdomain subdomain)
                             token (assoc :token token)
                             (seq resume) (assoc :resume resume)
                             policy (assoc :policy policy))))
        deadline (+ (System/currentTimeMillis) 15000)]
    (while (and (nil? @state) (< (System/currentTimeMillis) deadline))
      (Thread/sleep 50))
    (let [s @state]
      (when (nil? s)
        (throw (RuntimeException. "etunnel: welcome timeout")))
      (when-let [e (:error s)]
        ;; server error frame (e.g. client_outdated): surface code + message
        ;; verbatim instead of letting connect! time out with the text lost.
        (throw (ex-info e {:code (:code s)})))
      ;; Edge liveness probe (PROTOCOL.md 3a): negative interval disables it.
      ;; The base override is trimmed of trailing slashes like the Go SDK.
      (let [interval-ms (long (if (nil? edge-probe-interval) 0 edge-probe-interval))
            interval-ms (if (zero? interval-ms) default-edge-probe-interval-ms interval-ms)
            base (clojure.string/replace (str (or edge-probe-url "")) #"/+$" "")
            ^WebSocket ws ws
            closed (atom false)
            close-reason (atom "")
            exec (atom nil)
            close-with!
            (fn close-with! [reason]
              ;; idempotent: the first close wins and records its reason.
              (when (compare-and-set! closed false true)
                (reset! close-reason (if (clojure.string/blank? (str reason)) "client closed" (str reason)))
                (some-> ^ScheduledExecutorService @exec (.shutdownNow))
                (try (send-text! ws (json/generate-string {:type "bye" :reason @close-reason}))
                     (catch Exception _))
                (try (.join (.sendClose ws WebSocket/NORMAL_CLOSURE "bye"))
                     (catch Exception _)))
              nil)
            t (assoc s
                     :edge-probe-base base
                     :edge-state (atom :unknown)
                     :close-reason close-reason
                     :closed closed
                     :close-with! close-with!
                     :close! #(close-with! "client closed"))]
        (reset! exec (start-edge-probe! t close-with! interval-ms))
        t))))

(defn close!
  "Closes a tunnel opened by connect!: sends `bye` (reason `client closed`, or
  the given reason) and releases the socket. The state map is immutable, so
  closing the same tunnel twice is a no-op (the reason of the first close wins)."
  ([t]
   (when-let [f (:close! t)]
     (f))
   nil)
  ([t reason]
   (when-let [f (:close-with! t)]
     (f reason))
   nil))

(defn- next-delay
  "Exponential backoff step, capped at 30s."
  [delay]
  (min 30000 (* delay 2)))

(defn- jitter
  "+/-20% jitter so many clients don't retry in lockstep."
  [delay]
  (long (* delay (+ 0.8 (* (rand) 0.4)))))

(defn- try-connect!
  "connect! that reports failures on stderr and returns nil instead of throwing.
   client_outdated is terminal (retrying cannot help): exits non-zero."
  [server local token subdomain resume]
  (try
    (connect! server local :token token :subdomain subdomain :resume resume
              :edge-probe-interval (env-edge-probe-interval))
    (catch clojure.lang.ExceptionInfo e
      (binding [*out* *err*]
        (println "etunnel:" (.getMessage e)))
      (when (= (:code (ex-data e)) "client_outdated")
        (System/exit 1))
      nil)
    (catch Exception e
      (binding [*out* *err*]
        (println "etunnel:" (.getMessage e)))
      nil)))

(defn- await-disconnect
  "Blocks while the socket is still open, or until stopped is set."
  [^WebSocket ws stopped]
  (while (and (not @stopped) (not (.isInputClosed ws)) (not (.isOutputClosed ws)))
    (Thread/sleep 200)))

(defn -main [& args]
  (let [server (or (System/getenv "ETUNNEL_SERVER") "wss://t.etun.uk/tunnel")
        local (or (first args) (System/getenv "ETUNNEL_LOCAL") "3000")
        token (System/getenv "ETUNNEL_TOKEN")
        subdomain (System/getenv "ETUNNEL_SUBDOMAIN")]
    (if (= "0" (System/getenv "ETUNNEL_RECONNECT"))
      ;; original single-shot behavior: connect once, keep alive until interrupted
      (try
        (let [t (connect! server local :token token :subdomain subdomain
                           :edge-probe-interval (env-edge-probe-interval))]
          (println "TUNNEL_URL:" (:url t))
          (flush)
          @(promise))
        (catch Exception e
          (binding [*out* *err*]
            (println "etunnel:" (.getMessage e)))
          (System/exit 1)))
      (let [stopped (atom false)]
        (.addShutdownHook (Runtime/getRuntime)
                          (Thread. (reify Runnable
                                     (run [_] (reset! stopped true)))))
        (let [resume (atom "")] ; server-signed token: reclaim the same subdomain
          (loop [delay 500]
          (let [t (try-connect! server local token subdomain
                                (let [r @resume] (when (seq r) r)))]
            (if (nil? t)
              (when-not @stopped
                (Thread/sleep (jitter delay))
                (recur (next-delay delay)))
              (do
                (when (seq (:resume-token t)) (reset! resume (:resume-token t)))
                (println "TUNNEL_URL:" (:url t))
                (flush)
                (await-disconnect (:ws t) stopped)
                (when-not @stopped
                  (binding [*out* *err*]
                    (println "etunnel: disconnected, reconnecting"))
                  (Thread/sleep (jitter 500)) ; delay resets after a success
                  (recur 1000)))))))))))

;; --- CLI loopback login (RFC 8252 style; server /auth/cli/* endpoints) ---
;;   (def creds (etunnel-login! "https://t.etun.uk"))   ; opens the browser
;;   ;; -> {:api_token ... :subdomains [...] :plan ...}. Persist it and pass
;;   ;;    :api_token as the token key of future connect! calls.
(defn login-post!
  "POST body (map) as JSON to url; returns the decoded JSON map."
  [^String url body]
  (let [http (HttpClient/newHttpClient)
        req  (-> (HttpRequest/newBuilder (URI. url))
                 (.header "Content-Type" "application/json")
                 (.POST (HttpRequest$BodyPublishers/ofString (json/generate-string body)))
                 (.build))
        resp (.send http req (HttpResponse$BodyHandlers/ofString))]
    (when-not (= 200 (.statusCode resp))
      (throw (ex-info "etunnel: login: HTTP error" {:url url :status (.statusCode resp) :body (subs (.body resp) 0 (min 200 (count (.body resp))))})))
    (json/parse-string (.body resp) true)))

(defn etunnel-login!
  "CLI loopback login. Binds a random 127.0.0.1 port, opens the browser
  (prints the URL when headless), waits for the one-time code (10-minute
  budget), exchanges it. open-browser is an optional (fn [url])."
  ([server] (etunnel-login! server nil (* 10 60)))
  ([server open-browser timeout-secs]
   (let [base (clojure.string/replace server #"/+$" "")
         _ (assert (not (clojure.string/blank? base)) "etunnel: login: server required")
         srv (com.sun.net.httpserver.HttpServer/create (java.net.InetSocketAddress. "127.0.0.1" 0) 0)
         port (.getPort (.getAddress srv))
         q (java.util.concurrent.ArrayBlockingQueue. 1)
         done? (atom false)]
     (.createContext srv "/" (reify com.sun.net.httpserver.HttpHandler
                               (handle [_ ex]
                                 (let [uri (.getRequestURI ex)
                                       code (when (and (= "/callback" (.getPath uri))
                                                       (.getQuery uri)
                                                       (.startsWith ^String (.getQuery uri) "code="))
                                              (java.net.URLDecoder/decode (subs (.getQuery uri) 5) "UTF-8"))
                                       body (.getBytes "<!doctype html><p>Authorized. You can close this tab and return to the terminal.</p>" "UTF-8")]
                                   (doto (.getResponseHeaders ex) (.set "Content-Type" "text/html; charset=utf-8"))
                                   (.sendResponseHeaders ex (if code 200 404) (alength body))
                                   (with-open [os (.getResponseBody ex)] (.write os body))
                                   (when code (.offer q code))))))
     (.start srv)
     (try
       (let [start (login-post! (str base "/auth/cli/start")
                                {:redirect_uri (str "http://127.0.0.1:" port "/callback")})
             _ (when-not (and (:auth_url start) (:device_code start))
                 (throw (ex-info "etunnel: login: empty start payload" {})))
             opened (if open-browser
                      (do (open-browser (:auth_url start)) true)
                      (try (.browse (java.awt.Desktop/getDesktop) (URI. (:auth_url start))) true
                           (catch Throwable _ false)))]
         (when-not opened
           (binding [*out* *err*] (println "etunnel: authorize in your browser:" (:auth_url start))))
         (let [code (or (.poll q (long timeout-secs) java.util.concurrent.TimeUnit/SECONDS)
                        (throw (ex-info "etunnel: login timed out" {})))
               creds (login-post! (str base "/auth/cli/exchange")
                                  {:device_code (:device_code start) :code code})]
           (when-not (and (:api_token creds) (not (clojure.string/blank? (str (:api_token creds)))))
             (throw (ex-info "etunnel: login: no api_token in exchange response" {})))
           {:api_token (:api_token creds)
            :subdomains (vec (or (:subdomains creds) []))
            :plan (or (:plan creds) "")}))
       (finally (.stop srv 0))))))
