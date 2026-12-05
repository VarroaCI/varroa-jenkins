# Jenkins bar and theme

Varroa adds a bar to each Jenkins controller that it manages. The bar
shows the controller name and the mite status. It links back to the
controller in Varroa.

## The bar

The bar sits above the Jenkins page header. It is part of the page flow.
It scrolls away with the page, so the Jenkins header keeps its position.

The bar shows:

- The Varroa mark and the controller name.
- The mite status: "Mite linked" or "Mite offline".
- The cluster and namespace of the controller.
- An "Open in Varroa" link.
- The account menu, for a signed-in user.
- A break-glass marker that says the session is audited, for a break-glass session.

The bar shows icons only at 640 px and narrower. It hides the cluster
and namespace at 768 px and narrower.

## The theme

The Varroa theme gives Jenkins the Varroa colors and fonts. It also adds
the honeycomb pattern to the page field. The pattern fades out behind the
content, and it shows at the edges of the page, including the header area. On
Jenkins 2.588 the pattern also shows inside the page frame, behind the
cards. On a narrow screen it shows only at the bottom. It does not change
the page layout. The Varroa plugin owns the setting. Every controller
loads that plugin, so the theme needs no other plugin. The key needs this
plugin release or a later one. An older plugin reports it as an unknown
attribute.

```yaml
unclassified:
  varroaTheme:
    enabled: true
```

To turn the theme off at once, set `enabled: false`. Jenkins does not
save the setting. A bundle without the key turns the theme off at the
next Jenkins restart.

The built-in starter bundle turns the theme on. A controller with no
`spec.composedBundleRef` shows it after Varroa applies the starter
content. Jenkins needs no restart. A cell also uses the starter bundle,
so a break-glass session shows the theme. A controller with its own
bundle shows the theme only when its bundle sets the key.

### Light and dark

The theme picks the light or dark scheme in this order:

1. A Jenkins dark theme, when one is active.
2. The dashboard theme choice. The dashboard writes it to the
   `varroa-theme` cookie on `auth.cookieDomain`.
3. The light or dark setting of the browser.

A controller host outside `auth.cookieDomain` does not get the cookie.
That controller follows the browser setting.

## Colors

The bar uses the Varroa color tokens. It uses the dark tokens when a
Jenkins dark theme is active. It also uses them when the Varroa theme is
on and its scheme is dark. Otherwise the bar uses the light tokens.

The bar does not change any Jenkins element.

## Generated tokens

The color and layout tokens of the bar come from the frontend design
tokens. A generated sheet holds them for Jenkins. Do not edit the
generated sheet. To regenerate it, run `npm run gen:jenkins-tokens` in
the frontend project.
