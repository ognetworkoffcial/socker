# bash completion for socker (docker-style)
_socker_cmds="pull push search login logout run create start ps stop kill restart pause unpause rm rename update wait exec attach logs inspect top stats port cp events build images rmi tag save load import export commit history df version info doctor system image container"

_socker() {
  local cur prev cword
  COMPREPLY=()
  cur="${COMP_WORDS[COMP_CWORD]}"
  prev="${COMP_WORDS[COMP_CWORD-1]}"
  if [ "$COMP_CWORD" -eq 1 ]; then
    COMPREPLY=( $(compgen -W "$_socker_cmds" -- "$cur") )
    return 0
  fi
  local cmd="${COMP_WORDS[1]}"
  case "$cmd" in
    pull|push|rmi|tag|save|load|history)
      local imgs=$(socker images --format '{{.Repository}}:{{.Tag}}' 2>/dev/null)
      COMPREPLY=( $(compgen -W "$imgs" -- "$cur") ) ;;
    run|create|exec|start|stop|restart|kill|rm|logs|inspect|top|stats|port|pause|unpause|wait|update|attach|rename)
      local ctrs=$(socker ps -aq --format '{{.ID}} {{.Names}}' 2>/dev/null | awk '{print $1"\n"$2}')
      COMPREPLY=( $(compgen -W "$ctrs" -- "$cur") ) ;;
    system)
      COMPREPLY=( $(compgen -W "df events prune" -- "$cur") ) ;;
  esac
}
complete -F _socker socker
