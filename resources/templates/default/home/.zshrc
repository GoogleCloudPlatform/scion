# scion agent zshrc
# Source scion environment (written by sciontool init)
[ -f ~/.scion/scion-env ] && . ~/.scion/scion-env

# Add user-local bin directories to PATH when present (matches ~/.profile)
for _scion_bin in "$HOME/bin" "$HOME/.local/bin"; do
    case ":$PATH:" in
        *":$_scion_bin:"*) ;;
        *) [ -d "$_scion_bin" ] && PATH="$_scion_bin${PATH:+:$PATH}" ;;
    esac
done
unset _scion_bin
