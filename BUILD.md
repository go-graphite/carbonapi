General build notes
===================


Before you start
----------------

CarbonAPI builds with Go modules and the dependencies checked into `vendor/`.

PNG/SVG support is optional (but enabled by default if you are using Makefile) and requires cairo library and it's development packages (libcairo2-dev on Debian-based, cairo-devel on RHEL-compatible)


Requirements
------------

 - Go 1.26.0 or newer (see `go.mod`).
 - For PNG/SVG support only: cairo 1.12.0 or newer.


OSX Build Notes
---------------
Some additional steps may be needed to build carbonapi with cairo rendering on MacOSX.

Install cairo:

```
$ brew install Caskroom/cask/xquartz

$ brew install cairo --with-x11

```

Then follow build notes for Linux


Build Instructions
------------------

To get version with cairo support (required for PNG and SVG rendering) just run:

```
make
```


To get a version without cairo support, run:

```
make nocairo
```

