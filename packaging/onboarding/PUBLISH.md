# Publish the setup guide

From the repository root, build into an empty directory:

```sh
python3 -m unittest discover -s packaging/onboarding
python3 packaging/onboarding/build.py dist/onboarding
```

The output contains `index.html`, `.nojekyll` and `middlebird-setup.zip`. The ZIP contains the setup skill, tunnel instructions, plugin manifest and MIT license.

Publish those three output files to the root of [Middlebird-docs](https://github.com/jannosiilbek/Middlebird-docs). After GitHub Pages builds, download the ZIP without authentication, compare it with the local build and run the skill installation command shown on the page in an empty project.
