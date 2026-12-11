"""Command line of the pool-14 experiment.

Run from the repository root::

    python -m mf_router.experiments.pool14 verify
    python -m mf_router.experiments.pool14 pilot --model qwen3.6-35b-a3b
    python -m mf_router.experiments.pool14 freeze --model qwen3.6-35b-a3b
    python -m mf_router.experiments.pool14 collect --model qwen3.6-35b-a3b
    python -m mf_router.experiments.pool14 accept --model qwen3.6-35b-a3b
    python -m mf_router.experiments.pool14 merge
    python -m mf_router.experiments.pool14 pooled
"""

import argparse
import sys


def build_parser():
    parser = argparse.ArgumentParser(
        prog="python -m mf_router.experiments.pool14"
    )
    commands = parser.add_subparsers(dest="command", required=True)
    commands.add_parser(
        "verify",
        help="freeze the reference answers and replay the graders on the "
        "stored answers",
    )
    for name, help_text in (
        (
            "pilot",
            "answer the fixed pilot sample (10 training questions "
            "per dataset)",
        ),
        ("freeze", "record a model's configuration as the final one"),
        ("collect", "answer every question of the six datasets"),
        ("status", "print the answer and grade coverage of a model"),
        (
            "accept",
            "acceptance table of a collection (counts, duplicates, "
            "unknown ids)",
        ),
    ):
        command = commands.add_parser(name, help=help_text)
        command.add_argument("--model", required=True)
        if name == "collect":
            command.add_argument(
                "--dataset",
                action="append",
                help="collect only this dataset (repeatable)",
            )
    commands.add_parser(
        "merge",
        help="write the 14-model tables (historical answers plus the new "
        "ones) into the experiment folder",
    )
    commands.add_parser(
        "pooled",
        help="train one router per pool on the training questions of all "
        "six datasets and check it on their validation questions",
    )
    return parser


def main(argv=None):
    args = build_parser().parse_args(argv)
    if args.command == "verify":
        from . import verify

        return verify.main()
    from . import accept, collect, pooled

    if args.command == "pilot":
        return collect.main_pilot(args.model)
    if args.command == "freeze":
        print(collect.freeze(args.model)["models"][args.model]["config_id"])
        return 0
    if args.command == "collect":
        return collect.main_collect(args.model, args.dataset)
    if args.command == "status":
        return collect.main_status(args.model)
    if args.command == "accept":
        return accept.main_accept(args.model)
    if args.command == "merge":
        return accept.main_merge()
    return pooled.main_pooled()


if __name__ == "__main__":
    sys.exit(main())
