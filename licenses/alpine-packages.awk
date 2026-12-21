BEGIN {
    RS = ""
    FS = "\n"
    OFS = "\t"
    print "package", "version", "origin", "license"
}
{
    name = version = origin = license = ""
    for (i = 1; i <= NF; i++) {
        if ($i ~ /^P:/) name = substr($i, 3)
        if ($i ~ /^V:/) version = substr($i, 3)
        if ($i ~ /^o:/) origin = substr($i, 3)
        if ($i ~ /^L:/) license = substr($i, 3)
    }
    if (name == "" || version == "" || license == "") exit 1
    print name, version, origin, license
}
