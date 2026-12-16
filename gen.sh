git ls-files 'pipeline/*.go' 'aio/*.go' | grep -v "_test.go" > /tmp/golib-files
{
 cat /tmp/golib-files
 while IFS= read -r f; do
   printf '\n=== FILE: %s ===\n' "$f"
   cat "$f"
 done < /tmp/golib-files
} > ~/Downloads/golib-bundle.md
