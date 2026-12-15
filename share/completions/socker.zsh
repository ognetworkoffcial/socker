#compdef socker
_socker() {
  local -a cmds
  cmds=(pull push search login logout run create start ps stop kill restart pause unpause rm rename update wait exec attach logs inspect top stats port cp events build images rmi tag save load import export commit history df version info doctor)
  if (( CURRENT == 2 )); then
    _describe 'command' cmds
  fi
}
_socker "$@"
