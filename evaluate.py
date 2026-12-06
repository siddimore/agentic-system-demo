"""Run labeled synthetic packets and compare draft and verifier outcomes."""

import argparse
import json
import subprocess
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent


def evaluate(binary: Path, model: str) -> bool:
    fixtures = ROOT / "fixtures"
    labels = json.loads((fixtures / "labels.json").read_text(encoding="utf-8"))
    draft_matches = verified_matches = 0

    with tempfile.TemporaryDirectory() as output:
        for case_id, expected in labels.items():
            result = subprocess.run(
                [
                    str(binary.resolve()), "draft",
                    "-input", str(fixtures / f"{case_id}.json"),
                    "-dir", output, "-model", model,
                ],
                check=True, capture_output=True, text=True,
            )
            brief = json.loads(
                Path(result.stdout.splitlines()[0]).read_text(encoding="utf-8")
            )
            draft = brief["draft"]["finding"]["status"]
            verified = brief["verified"]["finding"]["status"]
            draft_matches += draft == expected
            verified_matches += verified == expected
            print(f"{case_id:10} expected={expected:9} draft={draft:9} verified={verified}")

    print(f"Draft {draft_matches}/{len(labels)} | Verified {verified_matches}/{len(labels)}")
    return verified_matches == len(labels)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path, help="path to the compiled Go executable")
    parser.add_argument("--model", default="scripted")
    args = parser.parse_args()
    try:
        passed = evaluate(args.binary, args.model)
    except subprocess.CalledProcessError as error:
        parser.exit(1, error.stderr or str(error))
    raise SystemExit(0 if passed else 1)
