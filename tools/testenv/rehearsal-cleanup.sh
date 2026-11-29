# Sourced by the rehearsals: on exit, pass or fail, leave nothing of the
# run open behind. Every open PR and change a run leaves costs every later
# reconcile (the bridge reads each open PR's branch), and slowed later
# runs past their timeouts (97 left open by 2026-11-29).
#
#   cleanup_run <repo> <project> <branch prefix>...
#
# closes each open PR whose title has ${RUN} (the bridge abandons its
# change, as whoever closed it), abandons what is still open of the run in
# Gerrit, and deletes the run's own GitHub branches (those named by the
# prefixes; the bridge's gerrit/* and gerrit-base/* go with their PRs).
# KEEP_RUN=1 keeps it all, to look at a failure.
cleanup_run() {
  local repo=$1 project=$2; shift 2
  if [[ "${KEEP_RUN:-}" == 1 ]]; then
    echo "KEEP_RUN=1: run ${RUN} left as it is"
    return
  fi
  echo
  echo "== Cleaning up run ${RUN}"
  local n c b prefix
  for n in $(me api "repos/${repo}/pulls?state=open&per_page=100" --paginate \
      --jq ".[] | select(.title | contains(\"${RUN}\")) | .number"); do
    me pr close -R "${repo}" "${n}" -c "Rehearsal ${RUN} cleanup." >/dev/null 2>&1 || echo "  could not close PR #${n}"
  done
  for c in $(gerrit "changes/?q=project:${project}+status:open+message:${RUN}&n=500" | jq -r '.[]._number'); do
    # The bridge may have abandoned it already, for its PR: a 409 then.
    gerrit_as AustinSchuh POST "changes/${c}/abandon" '{"message":"Rehearsal cleanup."}' >/dev/null 2>&1 || true
  done
  for prefix in "$@"; do
    for b in $(me api "repos/${repo}/git/matching-refs/heads/${prefix}" --jq '.[].ref'); do
      me api -X DELETE "repos/${repo}/git/${b}" --silent 2>/dev/null || echo "  could not delete ${b}"
    done
  done
  local left
  left=$(me api "repos/${repo}/pulls?state=open&per_page=100" --paginate --jq "[.[] | select(.title | contains(\"${RUN}\"))] | length" | awk '{s += $1} END {print s + 0}')
  echo "  open PRs of run ${RUN} left: ${left}"
}
