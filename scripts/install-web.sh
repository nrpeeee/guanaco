#!/bin/bash
exec "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)/install.sh" --browser "$@"