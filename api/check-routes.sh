#!/usr/bin/env zsh
#
# Pin bringyour.yml and sidecar.yml to the route tables of the services they
# document.
#
#   ./check-routes.sh /path/to/urnetwork/server
#
# The default checks the serving registries with Go and runs the OpenAPI schema
# tests with Python and PyYAML. Use --source-only without the toolchains or
# sibling modules. That path checks literal registrations and the API route
# access catalog.
#
# Extracts every router.NewRoute("METHOD", "/path", ...) and
# router.NewStreamingRoute("METHOD", "/path", ...) registration the api
# service serves (api/api.go plus the oauth authorization server routes it
# appends) and every method+path the two specs document, normalizes the two
# into the same shape, and exits non-zero if either side has something the
# other does not. A streaming route (one whose request body the server reads at the
# client's pace) is a route like any other here.
#
# An operation marked `x-status: planned` documents a route a later server
# change lands, so the spec can lead the server by one deploy. While the server
# does not register it, it is listed as planned, not drift. Once the server
# registers it the marker is stale, and that is drift: remove the marker. The
# server's api/spec_conformance_test.go TestSpecRoutesImplemented holds the
# markers to the route table the same way.
#
# The two specs are one table. bringyour.yml is here; Sidecar's routes, those api
# serves among them, are in <server>/../sidecar/api/sidecar.yml, without which
# this check can't tell what api may serve, so it fails. A path in both is drift,
# whatever serves it: a path has one home.
#
# Two groups of routes are documented elsewhere, and neither spec may
# list them: a path of theirs found there is drift. Each is checked against
# its own document instead, looked up beside the server checkout; when that
# document is not reachable its half of the check is skipped with a note
# rather than failed, so the script still works in a checkout without the sn
# repo beside the server.
#
#   - /competition/* is a separate security domain this api process serves:
#     <server>/../sn/api/competition.yml.
#   - /sn/ctf, /sn/ctf/* and /sn/openapi.yml are the operator's public SN
#     routes: <server>/../sn/api/operator.yml, which the server serves at
#     GET /sn/openapi.yml. That document also lists GET /sn/ledger/account,
#     which bringyour.yml lists too; every operation it lists must be a
#     registered route. The default check leaves it to the server's
#     api/spec_conformance_test.go.
#
# The /gkm/* routes are another exception, the other way round: sidecar.yml
# documents them, but server/cli/gkm serves them on its own host from sidecar's
# gkmservice package, so api must not register them: a gkm path in its table is
# drift. They are checked against that package's route table instead, looked up
# at <server>/../sidecar/gkmservice/routes.go, where each route is a net/http
# pattern in one string literal, as in "POST /gkm/groups/{group_id}/gen/{g}".
# A planned gkm operation may be missing from that table, as one may be from
# api's (below), but a table that names no route at all fails, so a table in
# another shape cannot pass by matching nothing. Until that file exists, or in a
# checkout without the sidecar repo beside the server, that half of the check is
# skipped with a note rather than failed.
#
# More generally, a path whose own `servers:` entry names none of its document's
# top-level servers is served on another host: /gkm/'s, /evs/'s at evs,
# /socket/'s at sockets, /dns/'s at dns, compute's /v1/ routes at compute
# (DESIGN-COMPUTE §14.3) and the model gateway's at the person's own computer. Its operations are not api's, planned or not, so they are left out of
# the comparison with api's table, and api registering one is drift. Each such
# host holds them to its own table: gkm's here, below, evs's in server/evshost's
# route table test, which reads sidecar.yml against the engine's routes, and the
# others in sidecar's own Test...RoutesMatchOpenApi, which hold a service's whole
# route table to the operations sidecar.yml gives its host, both ways.
#
# The source-only check uses zsh, awk, grep, sed, sort and comm.
#
# Normalization:
#   route  ([^/]+)   -> *      spec  {name} -> *
#   route  \.        -> .      (the route table escapes dots for its regex)
#
# That second rule matters for the three /.well-known/ discovery documents,
# which are the only routes registered with escaped dots. The server's own
# api/spec_conformance_test.go normalizePath() unescapes them the same way.
#
# Test files are excluded: they register routes that are not served.
#
# An operation marked `x-status: planned` documents a route a later change
# lands, so the spec can lead the implementation. It may be missing from the
# route table, as the server's api/spec_conformance_test.go allows.

set -u
emulate -L zsh
setopt no_nomatch pipe_fail

script_dir=${0:A:h}
spec=$script_dir/bringyour.yml

source_only=0
if [[ ${1:-} == --source-only ]]; then
    source_only=1
    shift
fi
if [[ $# -ne 1 ]]; then
    print -u2 "usage: ${0:t} [--source-only] <path to the urnetwork server checkout>"
    exit 2
fi

server_dir=${~1}
if [[ ! -d $server_dir ]]; then
    print -u2 "${0:t}: not a directory: $server_dir"
    exit 2
fi
if [[ ! -f $server_dir/api/api.go ]]; then
    print -u2 "${0:t}: $server_dir does not look like the server checkout (no api/api.go)"
    exit 2
fi
if [[ ! -f $spec ]]; then
    print -u2 "${0:t}: spec not found: $spec"
    exit 2
fi

# The siblings are found beside the path given, never beside a symlink's
# target: a track's server is a symlink to the main checkout's, and its own
# sidecar and sn sit beside the link. :a makes the path absolute and resolves
# . and .. as written; :A would follow the link.
competition_spec=${server_dir:a:h}/sn/api/competition.yml
operator_spec=${server_dir:a:h}/sn/api/operator.yml
gkm_routes=${server_dir:a:h}/sidecar/gkmservice/routes.go
sidecar_spec=${server_dir:a:h}/sidecar/api/sidecar.yml
if [[ ! -f $sidecar_spec ]]; then
    print -u2 "${0:t}: spec not found: $sidecar_spec"
    exit 2
fi

# the "METHOD /path" lines sn/api/operator.yml alone documents
operator_owned='^[A-Z]+ /sn/(ctf(/.*)?|openapi[.]yml)$'
if (( ! source_only )); then
    export URNETWORK_CONNECT_OPENAPI_SPEC="$spec"
    export URNETWORK_SIDECAR_OPENAPI_SPEC="$sidecar_spec"
    export URNETWORK_COMPETITION_OPENAPI_SPEC="$competition_spec"
    export GOWORK=off
    "${PYTHON:-python3}" -B "$script_dir/test_spec.py" || exit $?
    "${PYTHON:-python3}" -B "${sidecar_spec:h}/test_spec.py" || exit $?
    (
        cd "$server_dir" && go test -count=1 ./api ./evshost \
            -run '^Test(Spec|CompetitionSpec|EngineRoutesAreSidecarYmlsEvsOperations$|EveryRouteIsClassified$)'
    ) || exit $?
    (
        cd "${server_dir:a:h}/sidecar" && go test -count=1 . ./gkmservice ./socketsservice ./computeservice ./dnsservice ./sidecartest/specroutes \
            -run '^Test((Gkm|Sockets|Compute|Dns|Gateway)RoutesMatchOpenApi|SpecPair)$'
    )
    exit $?
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# spec_paths <file> -- the "METHOD /path" operations an OpenAPI document
# declares. Paths are the two-space keys under `paths:`; methods are their
# four-space children. Stops at the next top-level key (components:).
spec_paths() {
    awk '
        /^paths:[[:space:]]*$/ { inpaths = 1; next }
        /^[A-Za-z]/            { inpaths = 0 }
        !inpaths               { next }
        /^  \/[^ ]*:[[:space:]]*$/ { path = $1; sub(/:$/, "", path); next }
        /^    (get|put|post|patch|delete|head|options|trace):[[:space:]]*$/ {
            method = $1
            sub(/:$/, "", method)
            print toupper(method), path
        }
    ' "$1" | sed -e 's/{[^}]*}/*/g' | sort -u
}

# spec_planned <file> -- the "METHOD /path" operations an OpenAPI document
# marks `x-status: planned`: the six-space key of a method, as the server's
# spec test reads it (a quoted value or a trailing comment reads the same).
spec_planned() {
    awk -v quote="'" '
        /^paths:[[:space:]]*$/ { inpaths = 1; next }
        /^[A-Za-z]/            { inpaths = 0 }
        !inpaths               { next }
        /^  \/[^ ]*:[[:space:]]*$/ { path = $1; sub(/:$/, "", path); method = ""; next }
        /^    (get|put|post|patch|delete|head|options|trace):[[:space:]]*$/ {
            method = $1
            sub(/:$/, "", method)
            next
        }
        /^    [^ #]/           { method = ""; next }
        method != "" && /^      x-status:/ {
            value = $0
            sub(/^      x-status:[[:space:]]*/, "", value)
            sub(/[[:space:]]+#.*$/, "", value)
            sub(/[[:space:]]+$/, "", value)
            gsub(/"/, "", value)
            gsub(quote, "", value)
            if (value == "planned") print toupper(method), path
        }
    ' "$1" | sed -e 's/{[^}]*}/*/g' | sort -u
}

# other_host_paths <file> -- the paths whose own `servers:` entry names none of
# the document's top-level servers: each served on a host of its own, never api.
# A path's entry is its four-space `servers:` key, with each url a six-space list
# item; the document's are the top-level key's two-space items.
other_host_paths() {
    awk '
        function flush() {
            if (path != "" && own && !api) print path
            path = ""; own = 0; api = 0; inservers = 0
        }
        /^servers:[[:space:]]*$/      { intop = 1; next }
        intop && /^  - url:/          { top[$3] = 1; next }
        intop && /^[^ ]/              { intop = 0 }
        /^paths:[[:space:]]*$/        { inpaths = 1; next }
        /^[A-Za-z]/                   { if (inpaths) flush(); inpaths = 0 }
        !inpaths                      { next }
        /^  \/[^ ]*:[[:space:]]*$/    { flush(); path = $1; sub(/:$/, "", path); next }
        /^    servers:[[:space:]]*$/  { inservers = 1; next }
        inservers && /^      - url:/  { own = 1; if ($3 in top) api = 1; next }
        /^    [^ ]/                   { inservers = 0 }
        END                           { flush() }
    ' "$1" | sed -e 's/{[^}]*}/*/g' | sort -u
}

# on_paths <paths file> <operations file> -- the "METHOD /path" operations whose
# path the first file lists; off_paths those whose path it does not.
on_paths() {
    awk 'NR == FNR { listed[$1] = 1; next } ($2 in listed)' "$1" "$2"
}
off_paths() {
    awk 'NR == FNR { listed[$1] = 1; next } !($2 in listed)' "$1" "$2"
}

# --- the route table -------------------------------------------------------
# Read every literal registration and the classified routes of appended handlers.
# Their routes can use constants for path fragments. The API's
# TestEveryRouteIsClassified holds the catalog to the assembled route table.
route_files=()
for f in $server_dir/api/api.go $server_dir/api/oauth_routes.go $server_dir/oauth/handlers.go; do
    [[ -f $f ]] && route_files+=$f
done

{
    grep -ohE 'New(Streaming)?Route\("[A-Z*]*", "[^"]*"' $route_files \
        | sed -e 's/.*Route("//' -e 's/", "/ /' -e 's/"$//'
    if [[ -f $server_dir/api/route_authz.go ]]; then
        sed -nE 's@^[[:space:]]*"([A-Z*]+ /[^"]+)":[[:space:]]*routeAccess[A-Za-z]+,.*@\1@p' \
            $server_dir/api/route_authz.go
    fi
} \
    | sed -e 's/\\\\\./\./g' -e 's/(\[^\/\]+)/*/g' \
    | sort -u > $work/routes.all

# --- the specs -------------------------------------------------------------
spec_paths $spec > $work/spec.connect
spec_paths $sidecar_spec > $work/spec.sidecar
sort -u $work/spec.connect $work/spec.sidecar > $work/spec.all
{ other_host_paths $spec; other_host_paths $sidecar_spec } | sort -u > $work/paths.other
# a first file awk reads must not be empty, so it holds a line no path matches
print -- '-' >> $work/paths.other
grep -v -e ' /competition/' -e ' /gkm/' $work/spec.all | grep -Ev "$operator_owned" | off_paths $work/paths.other - > $work/spec
grep ' /competition/' $work/spec.all > $work/spec.competition
grep -E "$operator_owned" $work/spec.all > $work/spec.operator_listed
grep -v ' /gkm/' $work/spec.all | on_paths $work/paths.other - > $work/spec.other
# every planned operation, and those of api's own table
{ spec_planned $spec; spec_planned $sidecar_spec } | sort -u > $work/planned
grep -v -e ' /competition/' -e ' /gkm/' $work/planned | grep -Ev "$operator_owned" | off_paths $work/paths.other - > $work/spec.planned

# api's own routes, apart from the competition's, the operator's, gkm's and
# those of a path another host serves, which are drift there
grep -v -e ' /competition/' -e ' /gkm/' $work/routes.all | grep -Ev "$operator_owned" | off_paths $work/paths.other - > $work/routes
grep -v -e ' /competition/' -e ' /gkm/' $work/routes.all | on_paths $work/paths.other - > $work/routes.other
grep ' /competition/' $work/routes.all > $work/routes.competition
grep -E "$operator_owned" $work/routes.all > $work/routes.operator

drifted=0

report() {
    print -u2 "$1:"
    print -u2 -- "$2" | sed 's/^/  /' >&2
    drifted=1
}

# --- bringyour.yml and sidecar.yml -----------------------------------------
in_both=$(comm -12 <(awk '{ print $2 }' $work/spec.connect | sort -u) <(awk '{ print $2 }' $work/spec.sidecar | sort -u))
[[ -n $in_both ]] && report "in bringyour.yml and in sidecar.yml" "$in_both"

missing_from_spec=$(comm -23 $work/routes $work/spec)
comm -13 $work/routes $work/spec > $work/unregistered
# a planned operation the server does not register yet is listed, not drift
missing_from_server=$(comm -23 $work/unregistered $work/spec.planned)
planned_unregistered=$(comm -12 $work/unregistered $work/spec.planned)
# a planned operation the server registers has a stale marker
planned_registered=$(comm -12 $work/routes $work/spec.planned)

[[ -n $missing_from_spec ]] && report "registered but NOT in bringyour.yml or sidecar.yml" "$missing_from_spec"
[[ -n $missing_from_server ]] && report "in bringyour.yml or sidecar.yml but NOT registered" "$missing_from_server"
[[ -n $planned_registered ]] && \
    report "marked x-status: planned but registered (remove the marker from its spec)" "$planned_registered"

if [[ -n $planned_unregistered ]]; then
    print "planned (x-status: planned), not registered yet:"
    print -r -- "$planned_unregistered" | sed 's/^/  /'
fi

# a path another host serves is drift in api's table, documented or not; gkm's
# say so below, by their own name
registered_other=$(cat $work/routes.other)
[[ -n $registered_other ]] && report "registered by api but served on another host" "$registered_other"

# a competition path in either spec is drift on its own: they belong to
# sn/api/competition.yml and must not be dual-listed
listed_competition=$(cat $work/spec.competition)
[[ -n $listed_competition ]] && \
    report "in bringyour.yml or sidecar.yml but belongs in sn/api/competition.yml" "$listed_competition"

# likewise the routes sn/api/operator.yml owns
listed_operator=$(cat $work/spec.operator_listed)
[[ -n $listed_operator ]] && \
    report "in bringyour.yml or sidecar.yml but belongs in sn/api/operator.yml" "$listed_operator"

# --- gkmservice's route table ----------------------------------------------
grep ' /gkm/' $work/spec.sidecar > $work/spec.gkm
gkm_spec_count=$(grep -c . $work/spec.gkm)

# a gkm path in api's table is drift on its own, whatever gkmservice holds
registered_gkm=$(grep ' /gkm/' $work/routes.all)
[[ -n $registered_gkm ]] && report "registered by api but served by gkm" "$registered_gkm"

if [[ -f $gkm_routes ]]; then
    grep -ohE '"[A-Z]+ /gkm/[^"]*"' $gkm_routes \
        | sed -e 's/^"//' -e 's/"$//' -e 's/{[^}]*}/*/g' \
        | sort -u > $work/routes.gkm
    gkm_route_count=$(grep -c . $work/routes.gkm)
    gkm_planned_count=$(grep -c ' /gkm/' $work/planned)

    (( gkm_route_count == 0 )) && report "gkmservice's route table names no route" "$gkm_routes"

    gkm_missing=$(comm -23 $work/routes.gkm $work/spec.gkm)
    gkm_extra=$(comm -13 $work/routes.gkm $work/spec.gkm | comm -23 - $work/planned)

    [[ -n $gkm_missing ]] && report "in gkmservice's route table but NOT in sidecar.yml" "$gkm_missing"
    [[ -n $gkm_extra ]] && report "in sidecar.yml but NOT in gkmservice's route table" "$gkm_extra"

    print "gkm: $gkm_route_count routes in gkmservice's table, $gkm_spec_count documented operations ($gkm_planned_count planned)"
else
    print "gkm: $gkm_spec_count documented operations NOT CHECKED (no $gkm_routes)"
fi

other_count=$(grep -c . $work/spec.other)
print "other hosts: $other_count documented operations on paths with servers of their own, held to their own tables"

# --- sn/api/competition.yml ------------------------------------------------
route_count=$(grep -c . $work/routes)
spec_count=$(grep -c . $work/spec)
planned_count=$(grep -c . $work/spec.planned)
competition_route_count=$(grep -c . $work/routes.competition)

if [[ -f $competition_spec ]]; then
    spec_paths $competition_spec > $work/spec.sn
    competition_spec_count=$(grep -c . $work/spec.sn)

    competition_missing=$(comm -23 $work/routes.competition $work/spec.sn)
    competition_extra=$(comm -13 $work/routes.competition $work/spec.sn)

    [[ -n $competition_missing ]] && \
        report "registered but NOT in sn/api/competition.yml" "$competition_missing"
    [[ -n $competition_extra ]] && \
        report "in sn/api/competition.yml but NOT registered" "$competition_extra"

    competition_summary="$competition_route_count competition routes, $competition_spec_count documented in sn/api/competition.yml"
else
    competition_summary="$competition_route_count competition routes NOT CHECKED (no $competition_spec)"
fi

# --- sn/api/operator.yml ---------------------------------------------------
operator_route_count=$(grep -c . $work/routes.operator)

if [[ -f $operator_spec ]]; then
    spec_paths $operator_spec > $work/spec.operator.all
    grep -E "$operator_owned" $work/spec.operator.all > $work/spec.operator
    operator_spec_count=$(grep -c . $work/spec.operator.all)

    operator_missing=$(comm -23 $work/routes.operator $work/spec.operator)
    # every operation the document lists, its own and the shared ledger
    # route alike, is served
    operator_extra=$(comm -13 $work/routes.all $work/spec.operator.all)

    [[ -n $operator_missing ]] && \
        report "registered but NOT in sn/api/operator.yml" "$operator_missing"
    [[ -n $operator_extra ]] && \
        report "in sn/api/operator.yml but NOT registered" "$operator_extra"

    operator_summary="$operator_route_count operator routes, $operator_spec_count operations documented in sn/api/operator.yml"
else
    operator_summary="$operator_route_count operator routes NOT CHECKED (no $operator_spec)"
fi

if (( drifted == 0 )); then
    print "ok: $route_count registered routes, $spec_count documented operations ($planned_count planned); $competition_summary; $operator_summary; no drift"
else
    print -u2 "drift: $route_count registered routes, $spec_count documented operations ($planned_count planned); $competition_summary; $operator_summary"
fi

exit $drifted
