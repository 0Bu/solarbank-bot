#!/usr/bin/env python3
"""Unit and integration tests for release automation scripts and workflow invariants."""

from __future__ import annotations

import os
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
SCRIPTS_DIR = REPO_ROOT / "scripts"


def run(cmd: list[str], cwd: Path, check: bool = True) -> subprocess.CompletedProcess[str]:
    env = os.environ.copy()
    # Isolate temp git repos from host GPG signing and global hooks.
    env["GIT_CONFIG_GLOBAL"] = "/dev/null"
    env["GIT_CONFIG_NOSYSTEM"] = "1"
    proc = subprocess.run(cmd, cwd=cwd, text=True, capture_output=True, env=env)
    if check and proc.returncode != 0:
        raise AssertionError(
            f"command failed ({proc.returncode}): {' '.join(cmd)}\n"
            f"stdout:\n{proc.stdout}\nstderr:\n{proc.stderr}"
        )
    return proc


def git(args: list[str], cwd: Path, check: bool = True) -> str:
    return run(["git", *args], cwd=cwd, check=check).stdout.strip()


def commit_file(repo: Path, rel_path: str, content: str, msg: str) -> str:
    path = repo / rel_path
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")
    git(["add", rel_path], repo)
    git(
        ["-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", msg],
        repo,
    )
    return git(["rev-parse", "HEAD"], repo)


def make_repo_with_origin(tmp: Path) -> tuple[Path, Path]:
    origin = tmp / "origin.git"
    work = tmp / "work"
    run(["git", "init", "--bare", "-b", "main", str(origin)], cwd=tmp)
    run(["git", "clone", str(origin), str(work)], cwd=tmp)
    git(["checkout", "-B", "main"], work)

    # Copy real Helm chart and release scripts so helm lint + scripts run authentically.
    shutil.copytree(REPO_ROOT / "chart", work / "chart")
    (work / "chart" / "Chart.yaml").write_text(
        re.sub(
            r'(?m)^version:.*$',
            "version: 0.2.3",
            re.sub(
                r'(?m)^appVersion:.*$',
                'appVersion: "0.2.3"',
                (work / "chart" / "Chart.yaml").read_text(encoding="utf-8"),
            ),
        ),
        encoding="utf-8",
    )
    shutil.copytree(SCRIPTS_DIR, work / "scripts")
    (work / "cmd" / "solarbank-bot").mkdir(parents=True, exist_ok=True)
    (work / "cmd" / "solarbank-bot" / "main.go").write_text(
        "package main\nfunc main() {}\n", encoding="utf-8"
    )
    (work / "internal" / "runner").mkdir(parents=True, exist_ok=True)
    (work / "internal" / "runner" / "runner.go").write_text(
        "package runner\nconst V = 1\n", encoding="utf-8"
    )
    (work / "internal" / "runner" / "runner_test.go").write_text(
        "package runner\n", encoding="utf-8"
    )
    (work / "go.mod").write_text("module example.com/test\n\ngo 1.27\n", encoding="utf-8")
    (work / "go.sum").write_text("", encoding="utf-8")
    (work / "Dockerfile").write_text("FROM scratch\n", encoding="utf-8")
    (work / ".dockerignore").write_text(".git\n", encoding="utf-8")
    (work / "README.md").write_text("# test\n", encoding="utf-8")

    git(["add", "."], work)
    git(
        ["-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "initial"],
        work,
    )
    git(["push", "-u", "origin", "main"], work)
    return origin, work


def test_workflow_invariants() -> None:
    dependabot = (REPO_ROOT / ".github" / "dependabot.yml").read_text(encoding="utf-8")
    for eco in ("gomod", "docker", "github-actions"):
        assert f"package-ecosystem: {eco}" in dependabot, f"missing dependabot ecosystem {eco}"

    test_yml = (REPO_ROOT / ".github" / "workflows" / "test.yml").read_text(encoding="utf-8")
    assert "needs: [go, helm]" in test_yml
    assert "uses: ./.github/workflows/release.yml" in test_yml
    assert "workflow_dispatch" in test_yml

    automerge_yml = (
        REPO_ROOT / ".github" / "workflows" / "dependabot-automerge.yml"
    ).read_text(encoding="utf-8")
    assert 'workflows: ["test", "docker"]' in automerge_yml
    assert "group: dependabot-automerge" in automerge_yml
    assert "actions/checkout" not in automerge_yml, "automerge must not check out untrusted PR code"
    assert "commit.verification.verified != true" in automerge_yml
    assert "gh pr merge" in automerge_yml
    assert "gh workflow run test.yml" in automerge_yml

    release_yml = (REPO_ROOT / ".github" / "workflows" / "release.yml").read_text(encoding="utf-8")
    assert "group: release" in release_yml
    assert "cancel-in-progress: false" in release_yml
    # Build & push image MUST happen before pushing tag and bumping chart/Chart.yaml.
    build_pos = release_yml.index("uses: ./.github/actions/build-image")
    tag_pos = release_yml.index("Push release tag")
    bump_pos = release_yml.index("scripts/release-bump-chart.sh")
    gh_rel_pos = release_yml.index("gh release create")
    assert build_pos < tag_pos < bump_pos < gh_rel_pos, "wrong release step ordering"

    build_action = (REPO_ROOT / ".github" / "actions" / "build-image" / "action.yml").read_text(
        encoding="utf-8"
    )
    assert build_action.index("golang/govulncheck-action@") < build_action.index(
        "docker/build-push-action@"
    ), "govulncheck must run before build-push"

    # Verify all external uses: references are pinned to 40-char commit SHAs.
    files = [
        REPO_ROOT / ".github" / "workflows" / "test.yml",
        REPO_ROOT / ".github" / "workflows" / "docker.yml",
        REPO_ROOT / ".github" / "workflows" / "release.yml",
        REPO_ROOT / ".github" / "workflows" / "dependabot-automerge.yml",
        REPO_ROOT / ".github" / "actions" / "build-image" / "action.yml",
    ]
    uses_re = re.compile(r"uses:\s*([^\s#]+)")
    sha_re = re.compile(r"@[0-9a-f]{40}$")
    for f in files:
        for match in uses_re.finditer(f.read_text(encoding="utf-8")):
            ref = match.group(1)
            if ref.startswith("./"):
                continue
            assert sha_re.search(ref), f"unpinned action reference in {f.name}: {ref}"


def test_release_inputs_and_plan() -> None:
    with tempfile.TemporaryDirectory(prefix="solarbank-release-test-") as td:
        _, work = make_repo_with_origin(Path(td))
        plan_sh = str(work / "scripts" / "release-plan.sh")
        bump_sh = str(work / "scripts" / "release-bump-chart.sh")

        # 1. No tags yet -> v0.1.0 (honoring Chart.yaml 0.2.3 since 0.2.3 > nothing & untagged).
        head = git(["rev-parse", "HEAD"], work)
        assert run([plan_sh, head], work).stdout.strip() == "v0.2.3"

        # Tag initial commit as v0.2.3.
        git(["tag", "v0.2.3", head], work)
        git(["push", "origin", "refs/tags/v0.2.3"], work)

        # 2. Docs-only commit -> no release.
        c_doc = commit_file(work, "README.md", "# updated docs\n", "docs: update readme")
        git(["push", "origin", "main"], work)
        assert run([plan_sh, c_doc], work).stdout.strip() == ""

        # 3. Test-only commit -> no release.
        c_test = commit_file(
            work, "internal/runner/runner_test.go", "package runner\n// test\n", "test: add case"
        )
        git(["push", "origin", "main"], work)
        assert run([plan_sh, c_test], work).stdout.strip() == ""

        # 4. Runtime Go code change -> v0.2.4.
        c_code = commit_file(
            work, "internal/runner/runner.go", "package runner\nconst V = 2\n", "fix: bump const"
        )
        git(["push", "origin", "main"], work)
        assert run([plan_sh, c_code], work).stdout.strip() == "v0.2.4"

        # Simulate publishing v0.2.4: tag c_code, bump chart on main.
        git(["push", "origin", f"{c_code}:refs/tags/v0.2.4"], work)
        run([bump_sh, "0.2.4"], work)

        # Verify Chart.yaml on origin/main was bumped cleanly.
        git(["fetch", "origin", "main"], work)
        main_after_bump = git(["rev-parse", "origin/main"], work)
        chart_yaml = git(["show", f"{main_after_bump}:chart/Chart.yaml"], work)
        assert "version: 0.2.4" in chart_yaml
        assert 'appVersion: "0.2.4"' in chart_yaml

        # 5. Re-running plan on the chart-bump commit itself -> NO loop!
        assert run([plan_sh, main_after_bump], work).stdout.strip() == ""

        # 6. Idempotent re-run on already-tagged c_code -> returns v0.2.4, bump is no-op.
        assert run([plan_sh, c_code], work).stdout.strip() == "v0.2.4"
        before_noop = git(["rev-parse", "origin/main"], work)
        run([bump_sh, "0.2.4"], work)
        git(["fetch", "origin", "main"], work)
        assert git(["rev-parse", "origin/main"], work) == before_noop

        # 7. Running bump with older version -> refuses to downgrade.
        run([bump_sh, "0.2.2"], work)
        git(["fetch", "origin", "main"], work)
        assert git(["rev-parse", "origin/main"], work) == before_noop

        # 8. Superseded older commit (c_doc is ancestor of v0.2.4) -> skipped.
        assert run([plan_sh, c_doc], work).stdout.strip() == ""

        # 9. Dependabot Dockerfile update -> v0.2.5.
        git(["checkout", "-B", "main", "origin/main"], work)
        c_docker = commit_file(
            work, "Dockerfile", "FROM scratch\n# digest bump\n", "chore(deps): bump base image"
        )
        git(["push", "origin", "main"], work)
        assert run([plan_sh, c_docker], work).stdout.strip() == "v0.2.5"

        # 10. If a later main commit reverts the Dockerfile change -> c_docker is skipped.
        commit_file(work, "Dockerfile", "FROM scratch\n", "revert: restore dockerfile")
        git(["push", "origin", "main"], work)
        assert run([plan_sh, c_docker], work).stdout.strip() == ""

        # 11. Dependabot go.mod update -> v0.2.5.
        c_mod = commit_file(
            work, "go.mod", "module example.com/test\n\ngo 1.27\n// dep bump\n", "chore(deps): go"
        )
        git(["push", "origin", "main"], work)
        assert run([plan_sh, c_mod], work).stdout.strip() == "v0.2.5"

        # Simulate concurrent code commit landing while c_mod is being released:
        c_concurrent = commit_file(
            work, "cmd/solarbank-bot/main.go", "package main\nfunc main() { _ = 1 }\n", "feat: next"
        )
        git(["push", "origin", "main"], work)

        # Tag c_mod as v0.2.5 and bump chart on top of origin/main (which has c_concurrent).
        git(["push", "origin", f"{c_mod}:refs/tags/v0.2.5"], work)
        run([bump_sh, "0.2.5"], work)

        # Next queued run for c_concurrent MUST still see its code change and plan v0.2.6!
        assert run([plan_sh, c_concurrent], work).stdout.strip() == "v0.2.6"

        # 12. Manual minor bump in chart/Chart.yaml alongside a code change -> v0.3.0.
        git(["checkout", "-B", "main", "origin/main"], work)
        chart_path = work / "chart" / "Chart.yaml"
        chart_path.write_text(
            re.sub(
                r"(?m)^version:.*$",
                "version: 0.3.0",
                re.sub(
                    r'(?m)^appVersion:.*$',
                    'appVersion: "0.3.0"',
                    chart_path.read_text(encoding="utf-8"),
                ),
            ),
            encoding="utf-8",
        )
        git(["add", "chart/Chart.yaml"], work)
        (work / "internal" / "runner" / "runner.go").write_text(
            "package runner\nconst V = 3\n", encoding="utf-8"
        )
        git(["add", "internal/runner/runner.go"], work)
        git(
            [
                "-c",
                "user.name=Test",
                "-c",
                "user.email=test@example.com",
                "commit",
                "-m",
                "feat: minor release",
            ],
            work,
        )
        c_minor = git(["rev-parse", "HEAD"], work)
        git(["push", "origin", "main"], work)
        assert run([plan_sh, c_minor], work).stdout.strip() == "v0.3.0"


def main() -> int:
    test_workflow_invariants()
    test_release_inputs_and_plan()
    print("release automation tests: OK")
    return 0


if __name__ == "__main__":
    sys.exit(main())
