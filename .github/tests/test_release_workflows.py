import os
import subprocess
import tempfile
import unittest
from pathlib import Path

import yaml


ROOT = Path(__file__).resolve().parents[2]


def workflow_step(workflow, name):
    data = yaml.safe_load((ROOT / ".github/workflows" / workflow).read_text())
    return next(
        step["run"]
        for job in data["jobs"].values()
        for step in job.get("steps", [])
        if step.get("name") == name
    )


class ReleaseWorkflowTests(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.cwd = Path(self.directory.name)
        self.env = dict(os.environ, GITHUB_REPOSITORY="test/repository",
                        RUNNER_TEMP=str(self.cwd), GITHUB_OUTPUT=str(self.cwd / "output"),
                        TAG="v1.15.1", SHA="commit-sha", RUN_ID="42")

    def run_step(self, workflow, step, mock, **env):
        return subprocess.run(
            ["bash", "-e", "-o", "pipefail", "-c", mock + "\n" + workflow_step(workflow, step)],
            env={**self.env, **env}, cwd=self.cwd, capture_output=True, text=True, timeout=10,
        )

    def test_draft_cleanup_requires_verified_missing_tag(self):
        mock = """
gh() {
  if [[ "$*" == *"--method DELETE"* ]]; then
    printf '%s\\n' "$*" >> deleted
  else
    printf '123\\tv1.15.1\\n'
    return "${LIST_STATUS:-0}"
  fi
}
git() { return "$GIT_STATUS"; }
"""
        for git_status, list_status, expected_delete, expected_success in (
            (0, 0, False, True),
            (2, 0, True, True),
            (128, 0, False, False),
            (2, 1, False, False),
        ):
            with self.subTest(git_status=git_status, list_status=list_status):
                (self.cwd / "deleted").unlink(missing_ok=True)
                result = self.run_step(
                    "create-draft.yml", "Remove draft releases whose tags are gone",
                    mock, GIT_STATUS=str(git_status), LIST_STATUS=str(list_status),
                )
                self.assertEqual(result.returncode == 0, expected_success, result.stderr)
                self.assertEqual((self.cwd / "deleted").exists(), expected_delete)

    def test_selects_and_polls_exact_tag_run(self):
        mock = """
sleep() { :; }
gh() {
  if [[ "$1 $2" == "run list" ]]; then
    printf 'list\\n' >> calls
    printf '%s\\n' '[{"databaseId":91,"headBranch":"main","headSha":"commit-sha","event":"push"},{"databaseId":92,"headBranch":"v1.15.1","headSha":"different-sha","event":"push"},{"databaseId":93,"headBranch":"v1.15.1","headSha":"commit-sha","event":"workflow_dispatch"},{"databaseId":42,"headBranch":"v1.15.1","headSha":"commit-sha","event":"push"}]'
  elif [[ "$1 $2 $3" == "run view 42" ]]; then
    printf 'view\\n' >> calls
    if [[ "$MOCK_CONCLUSION" == success && ! -e polled ]]; then
      touch polled
      printf 'in_progress \\n'
    else
      printf 'completed %s\\n' "$MOCK_CONCLUSION"
    fi
  else
    return 1
  fi
}
"""
        for conclusion in ("success", "failure"):
            with self.subTest(conclusion=conclusion):
                for name in ("calls", "polled", "output"):
                    (self.cwd / name).unlink(missing_ok=True)
                result = self.run_step("publish-pypi.yml", "Wait for the bindings build of this tag",
                                       mock, MOCK_CONCLUSION=conclusion)
                self.assertEqual(result.returncode == 0, conclusion == "success", result.stderr)
                calls = (self.cwd / "calls").read_text().splitlines()
                self.assertEqual(calls.count("list"), 1)
                self.assertGreaterEqual(calls.count("view"), 1)
                if conclusion == "success":
                    self.assertEqual((self.cwd / "output").read_text(), "run_id=42\n")
                else:
                    self.assertFalse((self.cwd / "output").exists())

    def test_draft_release_combines_custom_and_generated_notes(self):
        mock = """
gh() {
  if [[ "$1 $2" == "api --paginate" ]]; then
    return 0
  fi
  if [[ "$1 $2" == "release create" ]]; then
    previous=""
    for arg in "$@"; do
      case "$arg" in
        --notes|--notes-file|--generate-notes) printf '%s\\n' "$arg" >> flags ;;
      esac
      if [[ "$previous" == "--notes" ]]; then
        printf '%s\\n' "$arg" > custom-notes
      fi
      previous="$arg"
    done
    return 0
  fi
  return 1
}
"""
        (self.cwd / "changelog.md").write_text("## What's Changed\\n\\n- test change\\n")
        result = self.run_step(
            "create-draft.yml", "Create or update the draft release", mock
        )
        self.assertEqual(result.returncode, 0, result.stderr + result.stdout)
        self.assertEqual(
            (self.cwd / "flags").read_text().splitlines(),
            ["--notes", "--generate-notes"],
        )
        self.assertIn("What's Changed", (self.cwd / "custom-notes").read_text())

    def test_requires_every_platform_and_source_artifact(self):
        mock = """
gh() {
  [[ "$1 $2 $3" == "run download 42" ]] || return 1
  local artifact="" target="" name=""
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --name) artifact="$2"; shift ;;
      --dir) target="$2"; shift ;;
    esac
    shift
  done
  if [[ "$artifact" == "$MISSING" ]]; then
    return 1
  fi
  case "$artifact" in
    wheels-linux-x64) name="linksocks-1.15.1-py3-none-manylinux_2_17_x86_64.manylinux2014_x86_64.whl" ;;
    wheels-linux-arm64) name="linksocks-1.15.1-py3-none-manylinux2014_aarch64.whl" ;;
    wheels-windows-amd64) name="linksocks-1.15.1-py3-none-win_amd64.whl" ;;
    wheels-macos-x64) name="linksocks-1.15.1-py3-none-macosx_11_0_x86_64.whl" ;;
    wheels-macos-arm64) name="linksocks-1.15.1-py3-none-macosx_11_0_arm64.whl" ;;
    source-dist) name="linksocks-1.15.1.tar.gz" ;;
    *) return 1 ;;
  esac
  if [[ "$artifact" == "$WRONG" ]]; then
    name="${name/1.15.1/1.15.0}"
  fi
  if [[ "$artifact" == "$EMPTY" ]]; then
    touch "$target/$name"
  else
    printf 'test' > "$target/$name"
  fi
}
"""
        cases = [
            ("", "", "", True),
            ("wheels-linux-arm64", "", "", False),
            ("source-dist", "", "", False),
            ("", "wheels-windows-amd64", "", False),
            ("", "", "wheels-macos-x64", False),
        ]
        for missing, wrong, empty, expected_success in cases:
            with self.subTest(missing=missing, wrong=wrong, empty=empty):
                import shutil
                for name in ("dist", "python-distributions"):
                    shutil.rmtree(self.cwd / name, ignore_errors=True)
                result = self.run_step(
                    "publish-pypi.yml", "Download all required distributions from the selected run",
                    mock, MISSING=missing, WRONG=wrong, EMPTY=empty,
                )
                self.assertEqual(result.returncode == 0, expected_success, result.stderr + result.stdout)
                if expected_success:
                    self.assertEqual(len(list((self.cwd / "dist").iterdir())), 6)


if __name__ == "__main__":
    unittest.main()
