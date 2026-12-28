FROM php:8.4-apache

# Serve files under /neo/
COPY . /var/www/html/neo/

# Allow .htaccess overrides; no directory listings
RUN echo '<Directory /var/www/html>\n\
    Options FollowSymLinks\n\
    AllowOverride All\n\
    Require all granted\n\
</Directory>' > /etc/apache2/conf-available/neo-site.conf \
    && a2enconf neo-site \
    && a2enmod rewrite

EXPOSE 80
