#!/bin/sh
# oxlint honours inline disable directives and has no option to refuse them, so lint
# fails on any: rules are configured in .oxlintrc.json only.
git grep --untracked -n -E '(eslint|oxlint)-(disable|enable)' -- .
case $? in
  0)
    echo 'Inline lint directives are not allowed: configure rules in harness/.oxlintrc.json.' >&2
    exit 1
    ;;
  1) exit 0 ;;
  *) exit 2 ;;
esac
