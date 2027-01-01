package gin

import (
	"html"
	"net/http"

	"github.com/gin-gonic/gin"
)

// The plain report page. Nothing on it comes from another site, it runs no
// script, and it never shows the reported file. Its words are a public text:
// the page is off (moderation.report_page) until the operator has approved
// them.

const reportPageStyle = `body{font-family:system-ui,sans-serif;max-width:40rem;margin:0 auto;padding:1rem;line-height:1.5;color:#1a1a1a}
h1{font-size:1.5rem}label{display:block;font-weight:600;margin-top:1rem}
input,select,textarea{width:100%;box-sizing:border-box;font:inherit;padding:.5rem;margin-top:.25rem}
button{margin-top:1.25rem;padding:.6rem 1.2rem;font:inherit}
.urgent{border-left:4px solid #b00020;padding:.5rem 1rem;background:#fff4f4;margin:1rem 0}
small{color:#555}`

const reportPageHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Report a file</title>
<style>` + reportPageStyle + `</style>
</head>
<body>
<h1>Report a file</h1>
<p>Use this form to tell us about a file stored on this server that should not be here. You do not need an account.</p>
<div class="urgent">
<p><strong>If a child is in danger right now, call the police first</strong> (112 in Europe, 911 in the United States).</p>
<p>You can also report child sexual abuse material to your country's hotline. The list of hotlines is at <a href="https://www.inhope.org/EN">inhope.org</a>.</p>
</div>
<form method="post" action="/report">
<label for="blob_hash">The file's address</label>
<input id="blob_hash" name="blob_hash" required autocomplete="off" placeholder="https://files.cloistr.xyz/...">
<small>Paste the link to the file. We never show the file on this page.</small>
<label for="reason">What is wrong</label>
<select id="reason" name="reason" required>
<option value="csam">It shows the sexual abuse of a child</option>
<option value="illegal">It is illegal for another reason</option>
<option value="abuse">It is harassment, a threat or violent content</option>
<option value="copyright">It infringes my copyright</option>
<option value="other">Something else</option>
</select>
<label for="details">Anything else we should know <small>(optional)</small></label>
<textarea id="details" name="details" rows="4" maxlength="2000"></textarea>
<label for="contact">How we can reach you <small>(optional)</small></label>
<input id="contact" name="contact" maxlength="200" autocomplete="email" placeholder="An email address or a Nostr key">
<small>Only if you want us to be able to ask you something or tell you what we did.</small>
<button type="submit">Send the report</button>
</form>
<h2>What happens next</h2>
<p>A person on our team reviews every report. If the file breaks the law or our rules, we remove it and may ban the account that uploaded it. Reports about the abuse of a child are handled first, and we keep the evidence for the authorities.</p>
<p><small>We do not store your IP address, only a coded fingerprint of it that lets us stop one sender from flooding us with reports. We keep what you write here, including how to reach you if you give it.</small></p>
</body>
</html>`

func reportResultHTML(ok bool, msg string) string {
	title, body := "Thank you", "<p>Your report has been received. A person on our team will review it.</p>"
	if !ok {
		title, body = "The report was not sent", "<p>"+html.EscapeString(msg)+"</p><p><a href=\"/report\">Back to the form</a></p>"
	}
	return `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>` + title + `</title>
<style>` + reportPageStyle + `</style>
</head>
<body>
<h1>` + title + `</h1>
` + body + `
</body>
</html>`
}

func setReportPageHeaders(c *gin.Context) {
	c.Header("Content-Type", "text/html; charset=utf-8")
	c.Header("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Referrer-Policy", "no-referrer")
}

// getReportPage serves the plain report page (moderation.report_page).
func getReportPage() gin.HandlerFunc {
	return func(c *gin.Context) {
		setReportPageHeaders(c)
		c.String(http.StatusOK, reportPageHTML)
	}
}
