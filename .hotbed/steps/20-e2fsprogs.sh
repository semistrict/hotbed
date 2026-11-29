command -v mke2fs >/dev/null || { sudo apt-get update -qq && sudo apt-get install -y -qq e2fsprogs; }
