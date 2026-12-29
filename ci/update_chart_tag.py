#!/usr/bin/env python3
"""Point anna-api's image tag in the my-apps Helm chart at the commit just built.

This replaces the old auto-PR plugin, which had a bug that made pipelines
rewrite each other's tags. The plugin used its regex only to *find* the
current value, then swapped it in with a plain string replace over the
whole file:

    content = content.replace(oldValue, newSha)   # first occurrence wins

Every pipeline in this repo tags its image with the same commit SHA, so
after a couple of builds several values can hold identical strings.
String-replacing anna's old value could land on the first line that
happens to contain it. This script instead anchors the replacement to the
key itself: it rewrites the `<key>: <value>` line (and only that line), so
a duplicated value elsewhere in the file can never be touched.

Usage: python3 update_chart_tag.py <tagKey> <commit message>

Environment:
    GITHUB_OAUTH_TOKEN  token with push access to the chart repo (secret)
    CI_COMMIT_SHA       the value to write (set by Woodpecker)
    CHART_OWNER/CHART_REPO/CHART_FILE  override the target if it ever
                        moves; default f-hj/my-apps
                        random/anna-api/values.yaml

Unlike the plugin -- which caught every error, logged it and exited 0 --
this exits non-zero on failure. A deploy step that silently does nothing
is how the wrong-tag bug went unnoticed; a red build is the fix working.
"""
import base64
import json
import os
import re
import sys
import time
import urllib.error
import urllib.request

API = "https://api.github.com"
# Same shape the old plugin accepted; commit SHAs and semver tags both fit.
VALUE = r"[A-Za-z0-9.]+"
ATTEMPTS = 5  # one push can run many pipelines at once; ride out PUT races


def request(method, url, token, payload=None):
    data = json.dumps(payload).encode("utf-8") if payload is not None else None
    req = urllib.request.Request(
        url,
        data=data,
        method=method,
        headers={
            "Authorization": f"token {token}",
            "Accept": "application/vnd.github+json",
            "User-Agent": "iziplay-update-chart-tag",
            "Content-Type": "application/json",
        },
    )
    with urllib.request.urlopen(req) as resp:
        return json.loads(resp.read().decode("utf-8"))


def main():
    if len(sys.argv) != 3:
        print("usage: update_chart_tag.py <tagKey> <commit message>")
        return 1

    key, message = sys.argv[1], sys.argv[2]
    token = os.environ.get("GITHUB_OAUTH_TOKEN", "")
    new_value = os.environ.get("CI_COMMIT_SHA", "")
    owner = os.environ.get("CHART_OWNER", "f-hj")
    repo = os.environ.get("CHART_REPO", "my-apps")
    path = os.environ.get("CHART_FILE", "random/anna-api/values.yaml")

    if not token:
        print("no GITHUB_OAUTH_TOKEN in the environment")
        return 1
    if not re.fullmatch(VALUE, new_value or ""):
        print(f"CI_COMMIT_SHA is missing or not a plausible tag: {new_value!r}")
        return 1

    # The old plugin hardcoded `master`; asking the API keeps this working
    # if the chart repo ever renames its default branch.
    branch = request("GET", f"{API}/repos/{owner}/{repo}", token)["default_branch"]
    line = re.compile(rf"^(?P<head>\s*{re.escape(key)}:\s*){VALUE}[ \t]*$", re.MULTILINE)
    file_url = f"{API}/repos/{owner}/{repo}/contents/{path}"

    for attempt in range(1, ATTEMPTS + 1):
        current = request("GET", f"{file_url}?ref={branch}", token)
        content = base64.b64decode(current["content"]).decode("utf-8")

        replaced, count = line.subn(rf"\g<head>{new_value}", content)
        if count == 0:
            print(f"'{key}:' not found in {owner}/{repo}:{path} -- refusing to guess")
            return 1
        if replaced == content:
            print(f"{key} already points at {new_value} -- nothing to do")
            return 0

        try:
            result = request("PUT", file_url, token, {
                "message": message,
                "content": base64.b64encode(replaced.encode("utf-8")).decode("ascii"),
                "sha": current["sha"],
                "branch": branch,
            })
            print(f"{key} -> {new_value} in {owner}/{repo}@{result['commit']['sha']}")
            return 0
        except urllib.error.HTTPError as e:
            # 409/422: another pipeline from the same push updated the file
            # between our GET and PUT. Re-read and re-apply on a fresh sha.
            if e.code not in (409, 422) or attempt == ATTEMPTS:
                print(f"PUT failed: {e.code} {e.read().decode('utf-8', 'replace')}")
                return 1
            print(f"write conflict (attempt {attempt}/{ATTEMPTS}), retrying...")
            time.sleep(2 * attempt)

    return 1


if __name__ == "__main__":
    sys.exit(main())